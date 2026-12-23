package transport

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	"github.com/lotekrelay/icebath/v2/pkg/registry"
)

type Registrant interface {
	Factories() map[provider.APIMode]provider.Factory
}

type Registry struct {
	registrants registry.List[Registrant]
	// Host-shared state inherited from the root transport, or nil if standalone.
	host *host
	// Cross-registry shared state (such as prompt-cache scaffolds).
	common *common
}

// shared returns the registry's shared state, initializing a local instance if standalone.
type common struct {
	scaffolds *scaffolds
}

// host stores transport-wide configuration, provider metadata, learned model facts, stall tracking, and root registry.
type host struct {
	config    *config.Config
	providers *provider.Registry
	models    Knower
	stalls    *stalls
	root      *Registry
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

func (r *Registry) Factories() map[provider.APIMode]provider.Factory {
	factories := map[provider.APIMode]provider.Factory{}
	for _, registrant := range r.registrants.All() {
		maps.Copy(factories, registrant.Factories())
	}
	return factories
}

func (r *Registry) shared() *common {
	if r.common == nil {
		r.common = &common{scaffolds: &scaffolds{}}
	}
	return r.common
}

// Register adds a registrant to this registry.
// Holder is implemented by registrants for providers that manage session message history externally
// (such as external agent protocols), delegating compaction to the provider.
type Holder interface {
	// Holds reports whether the provider for route stores session history externally.
	Holds(route provider.Route) bool
	// Compact compacts external session history for session on route.
	Compact(ctx context.Context, cfg *config.Config, route provider.Route, session string) (Compaction, error)
}

// Compaction describes the result of an external Holder compaction request.
type Compaction struct {
	// Summary message returned by the provider.
	Said string
	// True if the provider had no stored session history to compact.
	Skipped bool
}

// holder searches r and nested registries for a Holder supporting route.
func (r *Registry) holder(route provider.Route) Holder {
	if r == nil {
		return nil
	}
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			if found := nested.holder(route); found != nil {
				return found
			}
			continue
		}
		if found, ok := registrant.(Holder); ok && found.Holds(route) {
			return found
		}
	}
	return nil
}

// Holds reports whether any registered Holder manages session history for route.
func (r *Registry) Holds(route provider.Route) bool {
	return r.holder(route) != nil
}

// Compact delegates session compaction to the matching Holder for route, returning false if none handles it.
func (r *Registry) Compact(ctx context.Context, cfg *config.Config, route provider.Route, session string) (Compaction, bool, error) {
	found := r.holder(route)
	if found == nil {
		return Compaction{}, false, nil
	}
	done, err := found.Compact(ctx, cfg, route, session)
	return done, true, err
}

// Shedder is implemented by registrants with carriers that store provider compaction checkpoints,
// allowing obsolete checkpoints superseded by newer responses to be pruned from stored messages.
type Shedder interface {
	// Checkpointed reports whether carrier under key contains a provider compaction checkpoint.
	Checkpointed(key string, carrier []byte) bool
	// Shed strips checkpoints from carrier that are superseded by newer, returning nil if nothing remains.
	Shed(key string, newer, carrier []byte) ([]byte, bool)
}

// Shedder searches r and nested registries for a Shedder matching key and carrier.
func (r *Registry) Shedder(key string, carrier []byte) Shedder {
	if r == nil {
		return nil
	}
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			if found := nested.Shedder(key, carrier); found != nil {
				return found
			}
			continue
		}
		if found, ok := registrant.(Shedder); ok && found.Checkpointed(key, carrier) {
			return found
		}
	}
	return nil
}

func (r *Registry) Client(route provider.Route) (provider.Client, error) {
	client, err := r.wrapped(route)
	if err != nil {
		return nil, err
	}
	if route.Keeper == nil {
		return client, nil
	}
	return &kept{registry: r, client: client}, nil
}

// wrapped builds a transport client for route and applies spec.Prepare when declared.
func (r *Registry) wrapped(route provider.Route) (provider.Client, error) {
	client, err := r.make(route)
	if err != nil {
		return nil, err
	}
	if r.host != nil && r.host.providers != nil {
		if spec, ok := r.host.providers.RouteSpec(route); ok && spec.Prepare != nil {
			client = &prepared{registry: r, client: client, prepare: spec.Prepare}
		}
	}
	return client, nil
}

// prepared wraps a client to run spec.Prepare (e.g. starting a local server or loading a model) before streaming.
type prepared struct {
	registry *Registry
	mu       sync.Mutex
	client   provider.Client
	prepare  func(ctx context.Context, cfg *config.Config, route provider.Route, request *provider.Request, emit provider.StreamFunc) (provider.Route,
		error)
}

func (p *prepared) current() provider.Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.client
}

func (p *prepared) Route() provider.Route {
	return p.current().Route()
}

func (p *prepared) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	cfg := cmp.Or(request.Config, p.registry.host.config)
	emit := fn
	if emit == nil {
		emit = func(provider.StreamEvent) error { return nil }
	}
	active := p.current()
	current := active.Route()
	route, err := p.prepare(ctx, cfg, current, request, emit)
	if err != nil {
		return nil, err
	}
	if route.BaseURL != current.BaseURL || route.APIKey != current.APIKey || route.Project != current.Project {
		client, err := p.registry.make(route)
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		p.client = client
		p.mu.Unlock()
		active = client
	}
	return active.Stream(ctx, request, fn)
}

// wired resolves the effective API mode for chat-completions routes targeting endpoints that serve another mode.
func wired(route provider.Route, kinds ...provider.Spec) provider.Route {
	if route.Mode != provider.ModeChatCompletions {
		return route
	}
	if route.Resolved != nil {
		kinds = append([]provider.Spec{*route.Resolved}, kinds...)
	}
	if mode := provider.ModeAt(route.BaseURL, kinds...); mode != "" {
		route.Mode = mode
	}
	return route
}

// addressed returns candidate provider specs for route's provider name and base URL.
func (r *Registry) addressed(route provider.Route) []provider.Spec {
	providers := r.kinds()
	if providers == nil {
		return nil
	}
	var out []provider.Spec
	if route.Resolved == nil {
		if spec, ok := providers.RouteSpec(route); ok {
			out = append(out, spec)
		}
	}
	if spec, ok := providers.ByHost(route.BaseURL); ok {
		out = append(out, spec)
	}
	return out
}

// make constructs the transport client stack (token exchange, schema fitting, reasoning scrubbing,
// attempt recording, runaway-loop detection, and stream retries) for route.
func (r *Registry) make(route provider.Route) (provider.Client, error) {
	route = wired(route, r.addressed(route)...)
	factory, ok := r.Factories()[route.Mode]
	if !ok {
		return nil, fmt.Errorf("%s uses an unsupported request format: %s.", route.Provider, route.Mode)
	}
	made, err := factory(route)
	if err != nil {
		return nil, err
	}
	var root *Registry
	if r.host != nil {
		root = r.host.root
	}
	// Refresh dynamic route tokens before each request regardless of whether a host is attached.
	if root != nil || route.Token != nil {
		made = &exchanged{root: root, factory: factory, client: made}
	}
	var client provider.Client = &looping{client: &recorded{client: &scrubbed{client: &shaped{client: made}}}}
	if r.host == nil {
		return client, nil
	}
	return &retried{client: client, config: r.host.config, stalls: r.host.stalls}, nil
}

type Transport struct {
	Registry
}

func New(cfg *config.Config) *Transport {
	transportconfig.Register(cfg)
	t := &Transport{}
	t.Registry.host = &host{config: cfg, stalls: &stalls{sessions: map[string]int{}}, root: &t.Registry}
	t.Registry.common = &common{scaffolds: &scaffolds{}}
	return t
}

// Register adds a registrant, propagating host and shared state to nested registries.
func (t *Transport) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.common, nested.host = t.Registry.common, t.Registry.host
	}
	t.Registry.Register(registrant)
}

// Scaffold registers a static template prefix for user messages so prompt cache markers can end after it.
func (t *Transport) Scaffold(prefix string) {
	t.shared().scaffolds.add(prefix)
}

// Describe attaches the provider registry used for display names and spec lookups.
func (t *Transport) Describe(providers *provider.Registry) {
	t.host.providers = providers
}

// Know attaches the Knower host used for model capability and output-limit lookups during replays.
func (t *Transport) Know(models Knower) {
	t.host.models = models
}

// knower returns the attached Knower host, or nil if unavailable.
func (r *Registry) knower() Knower {
	if r == nil || r.host == nil {
		return nil
	}
	return r.host.models
}
