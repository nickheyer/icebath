// Package tokenizers counts text and request tokens for models using provider endpoints, cached local tokenizers, or length estimates.
// Missing tokenizers are downloaded asynchronously in the background so counting never blocks on network transfers.
package tokenizers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	tokenizersconfig "github.com/lotekrelay/icebath/v2/internal/tokenizers/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/tiktoken"
)

// How identifies the method used to obtain a token count.
type How int

const (
	// Estimated from text length because no tokenizer is available.
	Estimated How = iota
	// Counted by the provider's token-counting API.
	Provider
	// Counted locally with the model's tokenizer.
	Exact
)

// String returns a human-readable description of the counting method.
func (h How) String() string {
	switch h {
	case Exact:
		return "counted with the model's tokenizer"
	case Provider:
		return "counted by the provider"
	}
	return "estimated"
}

// Request contains the system prompt, messages, and tool definitions to be counted.
type Request struct {
	System   string
	Messages []*sessionsv1.Message
	Tools    []map[string]any
}

// Count contains a token count, the counting method, and the source name (empty when estimated).
type Count struct {
	Tokens int
	How    How
	By     string
}

// Chat specifies how messages are formatted before token counting.
type Chat int

const (
	// Template applies the tokenizer's chat template, falling back to Plain if absent.
	Template Chat = iota
	// OpenAI applies the OpenAI cookbook chat and tool token-overhead formula.
	OpenAI
	// Plain counts message content and tools directly without framing overhead.
	Plain
)

// Source identifies a tokenizer source.
type Source struct {
	// Encoding specifies a tiktoken encoding such as o200k_base.
	Encoding string
	// Repo and Revision identify a Hugging Face hub repository (defaulting to main).
	Repo, Revision string
	// Path points to a local snapshot directory or GGUF model file.
	Path string
	Chat Chat
}

// Name returns the display identifier for the tokenizer source.
func (s Source) Name() string {
	switch {
	case s.Encoding != "":
		return s.Encoding
	case s.Repo != "" && s.Revision != "" && s.Revision != "main":
		return s.Repo + "@" + s.Revision
	case s.Repo != "":
		return s.Repo
	}
	return s.Path
}

// key returns a unique cache key for the source.
func (s Source) key() string {
	return fmt.Sprintf("%s|%s|%s|%s|%d", s.Encoding, s.Repo, s.Revision, s.Path, s.Chat)
}

// Registrant supplies additional tokenizer sources for a route, such as local model files or plugin-defined providers.
type Registrant interface {
	// Tokenizers returns candidate sources in priority order, or nil for unsupported routes.
	Tokenizers(ctx context.Context, cfg *config.Config, route provider.Route) []Source
}

type Registry struct {
	registrants []Registrant
	// Parent Tokenizers manager when nested, or nil on the root instance.
	host *Tokenizers
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Tokenizers manager.
func (r *Registry) Host() *Tokenizers {
	return r.host
}

func (r *Registry) Tokenizers(ctx context.Context, cfg *config.Config, route provider.Route) []Source {
	var out []Source
	for _, registrant := range r.registrants {
		out = append(out, registrant.Tokenizers(ctx, cfg, route)...)
	}
	return out
}

// Tokenizers manages loading, caching, and downloading model tokenizers.
type Tokenizers struct {
	Registry
	config     *config.Config
	packages   *packages.Packages
	transports *transport.Registry
	catalog    Catalog
	// checks caches the hub's responses about candidate repositories.
	checks hubChecks

	mu      sync.Mutex
	loaded  map[string]*Model
	loading map[string]chan struct{}
	// Recent load failures, cached to throttle immediate retries.
	failed map[string]failure
	// Routes known to lack a provider token-counting endpoint.
	uncounted map[string]bool
	// Session-level download approvals and declines recorded by Offer.
	agreed   map[string]bool
	declined map[string]bool
	// resolved caches candidate tokenizers per route, and resolving tracks active background lookups (sources.go).
	resolved  map[string]resolution
	resolving map[string]bool
}

// failure records a load error and timestamp.
type failure struct {
	err error
	at  time.Time
}

// retryAfter is the cooldown period before retrying a failed tokenizer load.
const retryAfter = 10 * time.Minute

// New creates a Tokenizers manager using the provided config, package downloader, transports, and model catalog.
func New(cfg *config.Config, pk *packages.Packages, transports *transport.Registry, catalog Catalog) *Tokenizers {
	tokenizersconfig.Register(cfg)
	t := &Tokenizers{config: cfg, packages: pk, transports: transports, catalog: catalog, loaded: map[string]*Model{},
		loading: map[string]chan struct{}{}, failed: map[string]failure{}, uncounted: map[string]bool{}, agreed: map[string]bool{},
		declined: map[string]bool{}, resolved: map[string]resolution{}, resolving: map[string]bool{}}
	t.Registry.host = t
	return t
}

// Register adds a tokenizer registrant and binds nested registries to this Tokenizers instance.
func (t *Tokenizers) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = t
	}
	t.Registry.Register(registrant)
}

// ready returns the highest-priority loaded Model for route, starting background loads for any higher-priority candidates.
func (t *Tokenizers) ready(ctx context.Context, cfg *config.Config, route provider.Route) *Model {
	started := false
	for _, s := range t.sources(ctx, cfg, route, false) {
		if m := t.held(s); m != nil {
			return m
		}
		if !started {
			started = t.start(cfg, s)
		}
	}
	return nil
}

// Text returns the non-blocking token count for text using the route's loaded tokenizer or an estimate.
func (t *Tokenizers) Text(ctx context.Context, cfg *config.Config, route provider.Route, text string) Count {
	if m := t.ready(ctx, cfg, route); m != nil {
		return Count{Tokens: m.Text(text), How: Exact, By: m.Name()}
	}
	return Count{Tokens: contexts.EstimateText(text), How: Estimated}
}

// ImagePrice returns the per-image token cost for route, falling back to the default when unknown.
func (t *Tokenizers) ImagePrice(cfg *config.Config, route provider.Route) int {
	if t.catalog == nil {
		return provider.ImageTokens
	}
	learned, _ := t.catalog.ImageCost(cfg, route)
	return provider.ImagePrice(learned)
}

// Request returns the non-blocking token count for request, using the loaded tokenizer if ready or an estimate otherwise.
func (t *Tokenizers) Request(ctx context.Context, cfg *config.Config, route provider.Route, request Request, image int, replayed []int) Count {
	if m := t.ready(ctx, cfg, route); m != nil {
		return Count{Tokens: m.Request(request, image, replayed), How: Exact, By: m.Name()}
	}
	return Count{Tokens: contexts.Size(request.System, request.Messages, request.Tools, image, replayed), How: Estimated}
}

// Local counts request tokens, synchronously loading cached or local tokenizers first and triggering background downloads for uncached tokenizers.
func (t *Tokenizers) Local(ctx context.Context, cfg *config.Config, route provider.Route, request Request, image int) Count {
	for _, s := range t.sources(ctx, cfg, route, true) {
		m, err := t.wait(ctx, cfg, s, true)
		if err == nil {
			return Count{Tokens: m.Request(request, image, nil), How: Exact, By: m.Name()}
		}
		if errors.Is(err, errNotKept) {
			t.start(cfg, s)
			break
		}
		if errors.Is(err, errLoading) || ctx.Err() != nil {
			break
		}
	}
	return Count{Tokens: contexts.Size(request.System, request.Messages, request.Tools, image, nil), How: Estimated}
}

// Measure returns the most accurate available token count, preferring the provider's counting endpoint when enabled before falling back to Request.
func (t *Tokenizers) Measure(ctx context.Context, cfg *config.Config, route provider.Route, request Request, image int, replayed []int) Count {
	if count, ok := t.asked(ctx, cfg, route, request); ok {
		return count
	}
	return t.Request(ctx, cfg, route, request, image, replayed)
}

// asked returns the provider's own token count for a request, or false when disabled, unsupported, or failed.
func (t *Tokenizers) asked(ctx context.Context, cfg *config.Config, route provider.Route, request Request) (Count, bool) {
	if !cfg.GetBool(tokenizersconfig.AskProvider) || t.transports == nil {
		return Count{}, false
	}
	key := route.Spec + "|" + strings.TrimRight(route.BaseURL, "/") + "|" + route.Model
	t.mu.Lock()
	none := t.uncounted[key]
	t.mu.Unlock()
	if none {
		return Count{}, false
	}
	client, err := t.transports.Client(route)
	if err != nil {
		return Count{}, false
	}
	counter, ok := client.(provider.Counter)
	if !ok {
		t.mu.Lock()
		t.uncounted[key] = true
		t.mu.Unlock()
		return Count{}, false
	}
	messages := request.Messages
	if request.System != "" {
		messages = append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: request.System}}, messages...)
	}
	n, err := counter.Count(ctx, &provider.Request{Model: route.Model, Messages: messages, Tools: request.Tools, Config: cfg})
	if errors.Is(err, provider.ErrNoCount) {
		t.mu.Lock()
		t.uncounted[key] = true
		t.mu.Unlock()
		return Count{}, false
	}
	if err != nil || n <= 0 {
		return Count{}, false
	}
	return Count{Tokens: n, How: Provider, By: route.Provider}, true
}

// Ask prompts the user for download approval under key, returning nil if approved.
type Ask func(ctx context.Context, key, what, about string) error

// Offer prompts for download approval if the route's tokenizer is uncached, starting a background download when approved.
func (t *Tokenizers) Offer(ctx context.Context, cfg *config.Config, route provider.Route, session string, ask Ask) {
	if ask == nil || !cfg.GetBool(tokenizersconfig.Fetch) {
		return
	}
	finding, cancel := context.WithTimeout(ctx, offerWait)
	sources := t.sources(finding, cfg, route, true)
	cancel()
	for _, s := range sources {
		if t.held(s) != nil {
			return
		}
		key := s.key()
		t.mu.Lock()
		settled := t.agreed[key] || t.declined[session+"|"+key]
		t.mu.Unlock()
		if settled {
			return
		}
		// Load locally cached sources without prompting, and skip sources that fail to load.
		_, err := t.wait(ctx, cfg, s, true)
		switch {
		case err == nil, errors.Is(err, errLoading), ctx.Err() != nil:
			return
		case !errors.Is(err, errNotKept):
			continue
		}
		err = ask(ctx, "install:tokenizer:"+s.Name(), "Download the tokenizer for "+s.Name(), t.offered(s))
		if ctx.Err() != nil {
			return
		}
		t.mu.Lock()
		if err != nil {
			t.declined[session+"|"+key] = true
		} else {
			t.agreed[key] = true
			delete(t.failed, key)
		}
		t.mu.Unlock()
		if err == nil {
			t.start(cfg, s)
		}
		return
	}
}

// offerWait bounds metadata and hub lookups before Offer prompts the user.
const offerWait = 10 * time.Second

// offered formats the prompt description for downloading a tokenizer source.
func (t *Tokenizers) offered(s Source) string {
	if spec, ok := tiktoken.Lookup(s.Encoding); ok {
		var size int64
		for _, f := range spec.Files {
			size += f.Size
		}
		about := "Tiktoken encoding " + spec.Name + " from OpenAI"
		if size > 0 {
			about += ", " + strs.Size(float64(size))
		}
		return about + ", used to count this model's tokens."
	}
	return "Tokenizer files for " + s.Name() + " from the model hub, used for exact token counting."
}

// agreedKey is the context key indicating download permission was granted.
type agreedKey struct{}

// agreedTo marks ctx as permitted to download missing tokenizers.
func agreedTo(ctx context.Context) context.Context {
	return context.WithValue(ctx, agreedKey{}, true)
}

// agreedIn reports whether ctx permits downloading missing tokenizers.
func agreedIn(ctx context.Context) bool {
	agreed, _ := ctx.Value(agreedKey{}).(bool)
	return agreed
}

// isAgreed reports whether a session has approved downloading the source key.
func (t *Tokenizers) isAgreed(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.agreed[key]
}

// Model synchronously loads and returns the tokenizer for route, downloading if previously approved.
func (t *Tokenizers) Model(ctx context.Context, cfg *config.Config, route provider.Route) (*Model, error) {
	sources := t.sources(ctx, cfg, route, true)
	if len(sources) == 0 {
		return nil, fmt.Errorf("No tokenizer is known for %s on %s, so token counts can only be estimated.", route.Model, route.Provider)
	}
	var errs []error
	for _, s := range sources {
		loading := ctx
		if t.isAgreed(s.key()) {
			loading = agreedTo(ctx)
		}
		m, err := t.wait(loading, cfg, s, false)
		if err == nil {
			return m, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// Named loads a tokenizer by repository ID, local path, or tiktoken encoding name, allowing downloads.
func (t *Tokenizers) Named(ctx context.Context, cfg *config.Config, name string) (*Model, error) {
	s, err := sourceOf(name)
	if err != nil {
		return nil, err
	}
	// Explicitly named tokenizers are implicitly approved for download.
	return t.wait(agreedTo(ctx), cfg, s, false)
}

// Counter implements contexts.Counter for a specific route.
type Counter struct {
	host  *Tokenizers
	cfg   *config.Config
	route provider.Route
}

// Counter returns a contexts.Counter bound to cfg and route.
func (t *Tokenizers) Counter(cfg *config.Config, route provider.Route) *Counter {
	return &Counter{host: t, cfg: cfg, route: route}
}

// Text returns the token count for text and whether an exact tokenizer was used.
func (c *Counter) Text(text string) (int, bool) {
	n := c.host.Text(context.Background(), c.cfg, c.route, text)
	return n.Tokens, n.How == Exact
}

// Messages returns the framed token count for messages and whether an exact tokenizer was used.
func (c *Counter) Messages(messages []*sessionsv1.Message, image int, replayed []int) (int, bool) {
	if m := c.host.ready(context.Background(), c.cfg, c.route); m != nil {
		return m.Messages(messages, image, replayed), true
	}
	return contexts.Estimate(messages, image, replayed), false
}

// Request returns the framed token count for the full request and whether an exact tokenizer was used.
func (c *Counter) Request(system string, messages []*sessionsv1.Message, definitions []map[string]any, image int, replayed []int) (int,
	bool) {
	n := c.host.Request(context.Background(), c.cfg, c.route, Request{System: system, Messages: messages, Tools: definitions}, image, replayed)
	return n.Tokens, n.How == Exact
}

// By returns the active tokenizer name, or empty string if counts are estimated.
func (c *Counter) By() string {
	if m := c.host.ready(context.Background(), c.cfg, c.route); m != nil {
		return m.Name()
	}
	return ""
}
