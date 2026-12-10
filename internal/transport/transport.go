package transport

import (
	"cmp"
	"context"
	"fmt"
	"maps"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

type Registrant interface {
	Factories() map[provider.APIMode]provider.Factory
}

type Registry struct {
	registrants registry.List[Registrant]
	// What the host gives every client it and the registries nested in it make, nil in a registry of no host
	host *host
	// What the host and the registries nested in it share
	common *common
}

// What every registry of one host shares: the scaffolds whose end a prompt cache boundary goes at
type common struct {
	scaffolds *scaffolds
}

// What the registry shares with its host, its own when it belongs to none
func (r *Registry) shared() *common {
	if r.common == nil {
		r.common = &common{scaffolds: &scaffolds{}}
	}
	return r.common
}

// Settings and kinds of provider the clients of the host read, the models host a replay asks what is known of its model, the stalls of each
// session, and the registry every registrant of the host is in, whose registrants that stand on the wire each request goes through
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

// Registrant whose routes keep the messages of each session themselves, such as an agent program that holds a thread of its own:
// icebath's context engine leaves their sessions alone, and compacting one asks the registrant
type Holder interface {
	// Whether the route's provider keeps the messages of its sessions itself
	Holds(route provider.Route) bool
	// Compacts the messages the route's provider keeps for the session
	Compact(ctx context.Context, cfg *config.Config, route provider.Route, session string) (Compaction, error)
}

// What came of a compaction a holder was asked for
type Compaction struct {
	// A sentence of what came of it
	Said string
	// The provider keeps nothing of the session yet, so nothing was compacted
	Skipped bool
}

// Registrant that keeps the messages of the route's sessions, those of the registries nested in this one included. nil when none does,
// and for no registry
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

// Whether a registrant keeps the messages of the route's sessions itself
func (r *Registry) Holds(route provider.Route) bool {
	return r.holder(route) != nil
}

// Compacts the messages the route's provider keeps for the session, with what came of it. false when no registrant keeps it
func (r *Registry) Compact(ctx context.Context, cfg *config.Config, route provider.Route, session string) (Compaction, bool, error) {
	found := r.holder(route)
	if found == nil {
		return Compaction{}, false, nil
	}
	done, err := found.Compact(ctx, cfg, route, session)
	return done, true, err
}

// Registrant whose replies keep checkpoints of the provider's own compaction under a carrier key, of which only the newest is replayed, so
// a newer one makes every older one dead weight in the stored rows
type Shedder interface {
	// Whether the carrier the registrant keeps under the key holds a checkpoint
	Checkpointed(key string, carrier []byte) bool
	// The carrier kept under the key without the checkpoints the newer carrier, the one of the reply just stored, shadows, every other item
	// kept, and whether it held any. nil when nothing is left
	Shed(key string, newer, carrier []byte) ([]byte, bool)
}

// Registrant that keeps checkpoints in the carrier under the key, those of the registries nested in this one included. nil when none does,
// and for no registry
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
	client, err := r.make(route)
	if err != nil {
		return nil, err
	}
	if r.host != nil && r.host.providers != nil {
		if spec, ok := r.host.providers.RouteSpec(route); ok && spec.Prepare != nil {
			client = &prepared{registry: r, client: client, prepare: spec.Prepare}
		}
	}
	if route.Keeper == nil {
		return client, nil
	}
	return &kept{registry: r, client: client}, nil
}

// Client whose kind readies what answers each request before it goes out, such as a server of this computer started and its model loaded,
// the request sent on the route the readying gives
type prepared struct {
	registry *Registry
	client   provider.Client
	prepare  func(ctx context.Context, cfg *config.Config, route provider.Route, request *provider.Request, emit provider.StreamFunc) (provider.Route,
		error)
}

func (p *prepared) Route() provider.Route {
	return p.client.Route()
}

func (p *prepared) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	cfg := cmp.Or(request.Config, p.registry.host.config)
	emit := fn
	if emit == nil {
		emit = func(provider.StreamEvent) error { return nil }
	}
	current := p.client.Route()
	route, err := p.prepare(ctx, cfg, current, request, emit)
	if err != nil {
		return nil, err
	}
	if route.BaseURL != current.BaseURL || route.APIKey != current.APIKey || route.Project != current.Project {
		client, err := p.registry.make(route)
		if err != nil {
			return nil, err
		}
		p.client = client
	}
	return p.client.Stream(ctx, request, fn)
}

// Route as the wire that sends its requests takes it: a chat completions route at an address that serves another API in their place goes to
// that API's wire, as the route's resolved kind says, else the kinds given, such as the one that claims the address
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

// addressed returns the kinds besides the route's resolved kind that say which API its address serves: the kind the host names the route
// by when it resolved to none, then the kind that claims the address. None for a registry of no host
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

// Client of the route's API, the JSON schemas of its requests in a form every provider takes, the reasoning blocks of its reply text taken
// out, each attempt it sends recorded and told to the request, its replies cut once they turn into a runaway loop and its broken streams
// asked again
func (r *Registry) make(route provider.Route) (provider.Client, error) {
	route = wired(route, r.addressed(route)...)
	factory, ok := r.Factories()[route.Mode]
	if !ok {
		return nil, fmt.Errorf("%s uses a request format, %s, that icebath doesn't support.", route.Provider, route.Mode)
	}
	made, err := factory(route)
	if err != nil {
		return nil, err
	}
	var root *Registry
	if r.host != nil {
		root = r.host.root
	}
	// A route whose key is minted as requests go out has its key asked before each request, with or without a host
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

// Adds a registrant, a nested registry sharing what the host keeps and giving its clients what the host gives its own
func (t *Transport) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.common, nested.host = t.Registry.common, t.Registry.host
	}
	t.Registry.Register(registrant)
}

// Keeps the static scaffold of a user message just built from a template, such as a skill command's, so the prompt cache boundary of the
// requests that carry it goes where the scaffold ends
func (t *Transport) Scaffold(prefix string) {
	t.shared().scaffolds.add(prefix)
}

// Kinds of provider the host's clients name in what they tell the user, such as the provider whose credential was renewed
func (t *Transport) Describe(providers *provider.Registry) {
	t.host.providers = providers
}

// Models host a replay of the host asks what is known of its model, such as the least output the model takes
func (t *Transport) Know(models Knower) {
	t.host.models = models
}

// Models host the registry's host was given, nil for a registry of no host
func (r *Registry) knower() Knower {
	if r == nil || r.host == nil {
		return nil
	}
	return r.host.models
}
