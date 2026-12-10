// Package tokenizers counts a text's or a request's tokens for a model. A decision that needs the exact number asks the provider to count
// the request first. Otherwise the model's facts lead to its tokenizer: the Hugging Face repository in the provider's listing, a model
// file on this computer, the model's owner/name id as a hub repository, or the encoding that the provider's kind declares for all its
// models. The host saves fetched tokenizers in icebath's folder, loads each one once, and estimates from the text's length when
// no tokenizer is available. Counting never waits on a download: a missing tokenizer is fetched in the background and counts after that.
package tokenizers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/provider"
	tokenizersconfig "github.com/nickheyer/icebath/v2/internal/tokenizers/config"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/tiktoken"
)

// How a count was had
type How int

const (
	// From the length of the text, as icebath counted before: no tokenizer of the model is at hand
	Estimated How = iota
	// The provider's own counting of the request
	Provider
	// The model's own tokenizer
	Exact
)

// What a user reads of how a count was had
func (h How) String() string {
	switch h {
	case Exact:
		return "counted with the model's tokenizer"
	case Provider:
		return "counted by the provider"
	}
	return "estimated"
}

// What a count is of: the system prompt, the messages and the tool definitions of a request, as a provider is sent them
type Request struct {
	System   string
	Messages []*sessionsv1.Message
	Tools    []map[string]any
}

// Count is a number of tokens, how it was counted, and what counted it: an encoding, a hub repository, a file or the provider. By is
// empty when the count is an estimate.
type Count struct {
	Tokens int
	How    How
	By     string
}

// How a request's messages are framed for a model before its tokens are counted
type Chat int

const (
	// The tokenizer's own chat template, the text of each part alone where it carries none
	Template Chat = iota
	// The framing OpenAI's cookbook counts for its chat models: three tokens a message, three priming the reply, and its rule for tools
	OpenAI
	// The text of each part alone, nothing around it
	Plain
)

// One tokenizer a model counts with
type Source struct {
	// A tiktoken encoding by name, such as o200k_base
	Encoding string
	// A repository of the Hugging Face hub holding the tokenizer files, and its revision, main when empty
	Repo, Revision string
	// A snapshot folder or a GGUF model file on this computer
	Path string
	Chat Chat
}

// What the source is called in a count and on the lists of what is kept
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

// The source's identity among the tokenizers loaded
func (s Source) key() string {
	return fmt.Sprintf("%s|%s|%s|%s|%d", s.Encoding, s.Repo, s.Revision, s.Path, s.Chat)
}

// Registrant is a plugin that states tokenizers for a route's model beyond the model's facts, such as a local server's loaded model file
// or the tokenizers that an extension's provider declares.
type Registrant interface {
	// Tokenizers returns tokenizers for the route's model, the most exact first. It returns an empty list for a route of another kind.
	Tokenizers(ctx context.Context, cfg *config.Config, route provider.Route) []Source
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Tokenizers
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins count tokens and reach the tokenizers of models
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

// The tokenizers of this computer: those loaded, those loading, and how to fetch and keep more
type Tokenizers struct {
	Registry
	config     *config.Config
	packages   *packages.Packages
	transports *transport.Registry
	catalog    Catalog
	// checks keeps the hub's answers about candidate repositories.
	checks hubChecks

	mu      sync.Mutex
	loaded  map[string]*Model
	loading map[string]chan struct{}
	// Why a source last failed to load, kept a while so a turn does not try again at once
	failed map[string]failure
	// Models whose provider was found to count no tokens of its own, by kind, base address and model
	uncounted map[string]bool
	// Sources whose download a session agreed to, and those a session said no to, by session and source (Offer)
	agreed   map[string]bool
	declined map[string]bool
	// resolved keeps the tokenizers found for each route's model, and resolving marks the routes being resolved now (sources.go).
	resolved  map[string]resolution
	resolving map[string]bool
}

// Why a source failed and when
type failure struct {
	err error
	at  time.Time
}

// How long a source that failed to load is left before it is tried again
const retryAfter = 10 * time.Minute

// New returns the host. The catalog states each route's model's facts and its provider's kind, which *models.Models does.
func New(cfg *config.Config, pk *packages.Packages, transports *transport.Registry, catalog Catalog) *Tokenizers {
	tokenizersconfig.Register(cfg)
	t := &Tokenizers{config: cfg, packages: pk, transports: transports, catalog: catalog, loaded: map[string]*Model{},
		loading: map[string]chan struct{}{}, failed: map[string]failure{}, uncounted: map[string]bool{}, agreed: map[string]bool{},
		declined: map[string]bool{}, resolved: map[string]resolution{}, resolving: map[string]bool{}}
	t.Registry.host = t
	return t
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (t *Tokenizers) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = t
	}
	t.Registry.Register(registrant)
}

// The most exact tokenizer of the route's model already loaded, none when none is. The first source before it that is neither loaded
// nor failed a short while ago starts loading in the background, so a more exact one counts from a later time on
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

// Tokens of a text for the route's model: exact where its tokenizer is loaded, estimated otherwise. Never waits
func (t *Tokenizers) Text(ctx context.Context, cfg *config.Config, route provider.Route, text string) Count {
	if m := t.ready(ctx, cfg, route); m != nil {
		return Count{Tokens: m.Text(text), How: Exact, By: m.Name()}
	}
	return Count{Tokens: contexts.EstimateText(text), How: Estimated}
}

// Tokens one image costs the route's model: the price its provider's usage taught, the default while none is learned
func (t *Tokenizers) ImagePrice(cfg *config.Config, route provider.Route) int {
	if t.catalog == nil {
		return provider.ImageTokens
	}
	learned, _ := t.catalog.ImageCost(cfg, route)
	return provider.ImagePrice(learned)
}

// Tokens of a request for the route's model, the framing of the model's chat format with them, each picture at the image price and the
// reasoning the messages replay as replayed gives it, as Model.Request takes it: exact where its tokenizer is loaded, estimated otherwise.
// Never waits
func (t *Tokenizers) Request(ctx context.Context, cfg *config.Config, route provider.Route, request Request, image int, replayed []int) Count {
	if m := t.ready(ctx, cfg, route); m != nil {
		return Count{Tokens: m.Request(request, image, replayed), How: Exact, By: m.Name()}
	}
	return Count{Tokens: contexts.Size(request.System, request.Messages, request.Tools, image, replayed), How: Estimated}
}

// Tokens of a request as Request counts them, the model's tokenizer loaded first when nothing of it is to be downloaded, such as the
// tokenizer a model file of this computer carries. One that must be downloaded starts in the background and the request is estimated
// meanwhile. For a choice the exact number decides before the request goes out, such as the window a local model is loaded with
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

// Measure counts a request's tokens for a decision that needs the exact number. The provider counts the request when Provider counting is
// on and the provider has a count endpoint, within the context's deadline. Otherwise Request counts it with the image price and the
// reasoning replayed.
func (t *Tokenizers) Measure(ctx context.Context, cfg *config.Config, route provider.Route, request Request, image int, replayed []int) Count {
	if count, ok := t.asked(ctx, cfg, route, request); ok {
		return count
	}
	return t.Request(ctx, cfg, route, request, image, replayed)
}

// asked returns the provider's own count of a request. It returns false when Provider counting is off, the provider has no count
// endpoint, or the count failed.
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

// Ask puts a question through a session's approval gate under the key, nil once the user agreed.
type Ask func(ctx context.Context, key, what, about string) error

// Offer asks the session before the route's model's tokenizer is downloaded, and starts the download once agreed.
// Counts are estimated until it loads. A source a session declined is not asked of it again.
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
		// A source kept on this computer loads with no download, and one that fails to load gives way to the next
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

// offerWait is the time limit for reading a model's facts and the hub's answers before Offer asks.
const offerWait = 10 * time.Second

// What the question of a source's download says of it: what it counts, where it comes from, and its size where known
func (t *Tokenizers) offered(s Source) string {
	if spec, ok := tiktoken.Lookup(s.Encoding); ok {
		var size int64
		for _, f := range spec.Files {
			size += f.Size
		}
		about := "The tiktoken encoding " + spec.Name + ", from OpenAI"
		if size > 0 {
			about += ", " + strs.Size(float64(size))
		}
		return about + ". It counts this model's tokens."
	}
	return "Tokenizer files for " + s.Name() + ", from the model hub. They count this model's tokens exactly."
}

// agreedKey marks a context whose load may download, as a session agreed or a user named the tokenizer.
type agreedKey struct{}

// Context of a load that may download
func agreedTo(ctx context.Context) context.Context {
	return context.WithValue(ctx, agreedKey{}, true)
}

// Whether the load of the context may download
func agreedIn(ctx context.Context) bool {
	agreed, _ := ctx.Value(agreedKey{}).(bool)
	return agreed
}

// Whether a session agreed to the source's download
func (t *Tokenizers) isAgreed(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.agreed[key]
}

// The loaded tokenizer of the route's model, loading it now, downloaded where a session agreed. An error when none of the sources the
// providers name loads
func (t *Tokenizers) Model(ctx context.Context, cfg *config.Config, route provider.Route) (*Model, error) {
	sources := t.sources(ctx, cfg, route, true)
	if len(sources) == 0 {
		return nil, fmt.Errorf("No tokenizer is known for the model %s on %s, so its tokens can only be estimated.", route.Model, route.Provider)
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

// The loaded tokenizer of a name, loading it now: a repository of the Hugging Face hub (org/name, @revision after it), a snapshot folder
// or a GGUF file on this computer, or a tiktoken encoding
func (t *Tokenizers) Named(ctx context.Context, cfg *config.Config, name string) (*Model, error) {
	s, err := sourceOf(name)
	if err != nil {
		return nil, err
	}
	// A tokenizer a user named is one they agreed to download
	return t.wait(agreedTo(ctx), cfg, s, false)
}

// Counts for one route's model, as the context engines and the agent ask them: a contexts.Counter
type Counter struct {
	host  *Tokenizers
	cfg   *config.Config
	route provider.Route
}

// Counts for the route's model, exact where its tokenizer is loaded
func (t *Tokenizers) Counter(cfg *config.Config, route provider.Route) *Counter {
	return &Counter{host: t, cfg: cfg, route: route}
}

// Tokens of a text, and whether the model's tokenizer counted them
func (c *Counter) Text(text string) (int, bool) {
	n := c.host.Text(context.Background(), c.cfg, c.route, text)
	return n.Tokens, n.How == Exact
}

// Tokens of messages as the provider is sent them, the framing of the model's chat format with them, each picture at the image price and
// the reasoning they replay as replayed gives it, and whether the model's tokenizer counted them
func (c *Counter) Messages(messages []*sessionsv1.Message, image int, replayed []int) (int, bool) {
	if m := c.host.ready(context.Background(), c.cfg, c.route); m != nil {
		return m.Messages(messages, image, replayed), true
	}
	return contexts.Estimate(messages, image, replayed), false
}

// Tokens of a whole request priced as Messages prices its messages, and whether the model's tokenizer counted them
func (c *Counter) Request(system string, messages []*sessionsv1.Message, definitions []map[string]any, image int, replayed []int) (int,
	bool) {
	n := c.host.Request(context.Background(), c.cfg, c.route, Request{System: system, Messages: messages, Tools: definitions}, image, replayed)
	return n.Tokens, n.How == Exact
}

// What counts the route's model: the name of its tokenizer when one is loaded, empty when counts are estimated
func (c *Counter) By() string {
	if m := c.host.ready(context.Background(), c.cfg, c.route); m != nil {
		return m.Name()
	}
	return ""
}
