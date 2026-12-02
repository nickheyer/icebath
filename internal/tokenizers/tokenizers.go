// Package tokenizers counts the tokens of a text or a request for a model with the model's own tokenizer: it learns from the provider
// plugins which tokenizer each model counts with, keeps the tokenizers it fetched in icebath's folder, loads them once, and counts with
// them, the provider's own counting or the estimate icebath always had standing in where no tokenizer is at hand. Counting never waits
// on a download: a tokenizer missing is fetched in the background and counts from the next time on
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

// What a person reads of how a count was had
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

// A number of tokens with how it was had and what counted it, such as o200k_base or Qwen/Qwen3-8B; By is empty for an estimate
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

// What a provider knows of the tokenizers the models of its kind count with
type Registrant interface {
	// Tokenizers the route's model counts with, the most exact first; none for a route of another kind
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

	mu      sync.Mutex
	loaded  map[string]*Model
	loading map[string]chan struct{}
	// Why a source last failed to load, kept a while so a turn does not try again at once
	failed map[string]failure
	// Models whose provider was found to count no tokens of its own, by kind, base address and model
	uncounted map[string]bool
}

// Why a source failed and when
type failure struct {
	err error
	at  time.Time
}

// How long a source that failed to load is left before it is tried again
const retryAfter = 10 * time.Minute

func New(cfg *config.Config, pk *packages.Packages, transports *transport.Registry) *Tokenizers {
	tokenizersconfig.Register(cfg)
	t := &Tokenizers{config: cfg, packages: pk, transports: transports, loaded: map[string]*Model{}, loading: map[string]chan struct{}{},
		failed: map[string]failure{}, uncounted: map[string]bool{}}
	t.Registry.host = t
	return t
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (t *Tokenizers) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = t
	}
	t.Registry.Register(registrant)
}

// The most exact tokenizer of the route's model already loaded, none when none is; the first source before it that is neither loaded
// nor failed a short while ago starts loading in the background, so a more exact one counts from a later time on
func (t *Tokenizers) ready(ctx context.Context, cfg *config.Config, route provider.Route) *Model {
	started := false
	for _, s := range t.Registry.Tokenizers(ctx, cfg, route) {
		if m := t.held(s); m != nil {
			return m
		}
		if !started {
			started = t.start(cfg, s)
		}
	}
	return nil
}

// Tokens of a text for the route's model: exact where its tokenizer is loaded, estimated otherwise; never waits
func (t *Tokenizers) Text(ctx context.Context, cfg *config.Config, route provider.Route, text string) Count {
	if m := t.ready(ctx, cfg, route); m != nil {
		return Count{Tokens: m.Text(text), How: Exact, By: m.Name()}
	}
	return Count{Tokens: contexts.Tokens(text), How: Estimated}
}

// Tokens of a request for the route's model, the framing of the model's chat format with them: exact where its tokenizer is loaded,
// estimated otherwise; never waits
func (t *Tokenizers) Request(ctx context.Context, cfg *config.Config, route provider.Route, request Request) Count {
	if m := t.ready(ctx, cfg, route); m != nil {
		return Count{Tokens: m.Request(request), How: Exact, By: m.Name()}
	}
	return Count{Tokens: contexts.Size(request.System, request.Messages, request.Tools), How: Estimated}
}

// Tokens of a request as Request counts them, the model's tokenizer loaded first when nothing of it is to be downloaded, such as the
// tokenizer a model file of this computer carries; one that must be downloaded starts in the background and the request is estimated
// meanwhile. For a choice the exact number decides before the request goes out, such as the window a local model is loaded with
func (t *Tokenizers) Local(ctx context.Context, cfg *config.Config, route provider.Route, request Request) Count {
	for _, s := range t.Registry.Tokenizers(ctx, cfg, route) {
		m, err := t.wait(ctx, cfg, s, true)
		if err == nil {
			return Count{Tokens: m.Request(request), How: Exact, By: m.Name()}
		}
		if errors.Is(err, errNotKept) {
			t.start(cfg, s)
			break
		}
		if errors.Is(err, errLoading) || ctx.Err() != nil {
			break
		}
	}
	return Count{Tokens: contexts.Size(request.System, request.Messages, request.Tools), How: Estimated}
}

// Tokens of a request as Request counts them, the provider asked to count it where no tokenizer of the model is loaded and the settings
// allow, within the context's deadline
func (t *Tokenizers) Measure(ctx context.Context, cfg *config.Config, route provider.Route, request Request) Count {
	count := t.Request(ctx, cfg, route, request)
	if count.How == Exact || !cfg.GetBool(tokenizersconfig.AskProvider) || t.transports == nil {
		return count
	}
	key := route.Spec + "|" + strings.TrimRight(route.BaseURL, "/") + "|" + route.Model
	t.mu.Lock()
	none := t.uncounted[key]
	t.mu.Unlock()
	if none {
		return count
	}
	client, err := t.transports.Client(route)
	if err != nil {
		return count
	}
	counter, ok := client.(provider.Counter)
	if !ok {
		t.mu.Lock()
		t.uncounted[key] = true
		t.mu.Unlock()
		return count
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
		return count
	}
	if err != nil || n <= 0 {
		return count
	}
	return Count{Tokens: n, How: Provider, By: route.Provider}
}

// The loaded tokenizer of the route's model, loading it now, fetched when the settings allow; an error when none of the sources the
// providers name loads
func (t *Tokenizers) Model(ctx context.Context, cfg *config.Config, route provider.Route) (*Model, error) {
	sources := t.Registry.Tokenizers(ctx, cfg, route)
	if len(sources) == 0 {
		return nil, fmt.Errorf("No tokenizer is known for the model %s of %s, so its tokens can only be estimated.", route.Model, route.Provider)
	}
	var errs []error
	for _, s := range sources {
		m, err := t.wait(ctx, cfg, s, false)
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
	return t.wait(ctx, cfg, s, false)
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

// Tokens of messages as the provider is sent them, the framing of the model's chat format with them, and whether the model's tokenizer
// counted them
func (c *Counter) Messages(messages []*sessionsv1.Message) (int, bool) {
	if m := c.host.ready(context.Background(), c.cfg, c.route); m != nil {
		return m.Messages(messages), true
	}
	return contexts.Estimate(messages), false
}

// Tokens of a whole request, and whether the model's tokenizer counted them
func (c *Counter) Request(system string, messages []*sessionsv1.Message, definitions []map[string]any) (int, bool) {
	n := c.host.Request(context.Background(), c.cfg, c.route, Request{System: system, Messages: messages, Tools: definitions})
	return n.Tokens, n.How == Exact
}

// What counts the route's model: the name of its tokenizer when one is loaded, empty when counts are estimated
func (c *Counter) By() string {
	if m := c.host.ready(context.Background(), c.cfg, c.route); m != nil {
		return m.Name()
	}
	return ""
}
