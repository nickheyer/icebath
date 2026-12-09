package models

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	pkgregistry "github.com/nickheyer/icebath/v2/pkg/registry"
)

// Registrant is what a plugin registers with the host: a Lister that reads a provider's listing, a Guard that judges a pick, or both. Kinds
// names the provider kinds it answers for, and nil stands for every kind. A registry registered into the host's own hands its registrants
// over.
type Registrant interface {
	Kinds() []string
}

// serves reports whether the registrant answers for the kind: one of the kinds it names, or any kind when it names none.
func serves(registrant Registrant, kind string) bool {
	kinds := registrant.Kinds()
	return kinds == nil || slices.Contains(kinds, kind)
}

// Env is what a registrant is asked about: the route, the settings of its profile, and the host that reaches everything else known.
type Env struct {
	Host   *Models
	Config *config.Config
	Route  provider.Route
	// Refresh asks the registrant to read the provider again now, regardless of what is cached.
	Refresh bool
}

// Cache returns the path of the profile's cache file with the name.
func (e *Env) Cache(name string) string {
	return e.Host.of(e.Config).file(name)
}

// Registry holds the registrants of the host.
type Registry struct {
	registrants pkgregistry.List[Registrant]
	// host is the host the registry belongs to, set on the host's own registry.
	host *Models
	// into is the registry this one was registered into, which holds its registrants. It is nil for the host's own.
	into *Registry
}

// Register adds a registrant to the host's one list. A registry registered into another hands over its registrants once, then registers
// into the host and answers as the host does, so no list is nested in another.
func (r *Registry) Register(registrant Registrant) {
	root := r.root()
	if nested, ok := registrant.(*Registry); ok {
		if nested.root() == root {
			return
		}
		held := nested.registrants.All()
		nested.into = root
		root.registrants.Register(held...)
		return
	}
	root.registrants.Register(registrant)
}

// Kinds returns nil, as the host asks each registrant a registry hands over about its own kinds.
func (r *Registry) Kinds() []string {
	return nil
}

// root returns the registry that has every registrant: the host's own, which every registry registered into it answers through.
func (r *Registry) root() *Registry {
	for r.into != nil {
		r = r.into
	}
	return r
}

// Host returns the host the registry belongs to, through which plugins reach the listings, facts and prices of models.
func (r *Registry) Host() *Models {
	if r == nil {
		return nil
	}
	return r.root().host
}

// Former is a Lister that answers for the routes of one request format before the Listers of their kinds, such as a program that serves
// the models of its own sign-in regardless of the provider's kind. It is not asked about a route of another format.
type Former interface {
	Lister
	Format() provider.APIMode
}

// ServerProber identifies an inference server at an unclaimed local endpoint, asking with the headers given, which carry the route's key
// in the form the route sends it.
type ServerProber interface {
	ProbeServer(ctx context.Context, cfg *config.Config, base string, headers map[string]string) (kind string, hit bool, timedOut bool)
}

// EndpointLister handles model listing for a specific detected server kind before standard /models probing.
type EndpointLister interface {
	ListEndpoint(ctx context.Context, cfg *config.Config, normalized string, headers map[string]string, serverKind string) (rows []provider.Facts, handled bool, err error)
}

// EndpointEnricher augments standard /models listing rows with server-specific metadata.
type EndpointEnricher interface {
	EnrichEndpoint(ctx context.Context, cfg *config.Config, rows []provider.Facts, root string, headers map[string]string, items []any, serverKind string)
}

// ModelProber reads facts for a single model from an identified local server kind.
type ModelProber interface {
	ProbeModel(ctx context.Context, env *Env, serverKind string) (provider.Facts, bool)
}

// list returns the listing of the route: from the Former of its request format that answers, otherwise from the first other Lister of its
// kind that answers, otherwise from the first Lister of the kind that claims the host of the route's address, asked about the route as
// it is, with its own key and address. Each registrant is asked only about the kinds it answers for.
func (r *Registry) list(ctx context.Context, env *Env) ([]provider.Facts, bool) {
	registrants := r.root().registrants.All()
	kind := env.Route.Spec
	for _, registrant := range registrants {
		if former, ok := registrant.(Former); ok && former.Format() == env.Route.Mode && serves(registrant, kind) {
			if rows, ok := former.List(ctx, env); ok {
				return rows, true
			}
		}
	}
	if rows, ok := firstListing(ctx, env, registrants, func(registrant Registrant) bool { return serves(registrant, kind) }); ok {
		return rows, true
	}
	host := env.Host
	if host == nil {
		host = r.Host()
	}
	if host == nil || strings.TrimSpace(env.Route.BaseURL) == "" {
		return nil, false
	}
	claimed := host.Kind(env.Route.BaseURL)
	if claimed == "" || claimed == kind {
		return nil, false
	}
	// A registrant for every kind was asked already, so only those that name the claiming kind are asked again
	return firstListing(ctx, env, registrants, func(registrant Registrant) bool { return slices.Contains(registrant.Kinds(), claimed) })
}

// firstListing returns the rows of the first Lister among the registrants that is not a Former, that asks takes, and that answers for the
// route.
func firstListing(ctx context.Context, env *Env, registrants []Registrant, asks func(registrant Registrant) bool) ([]provider.Facts, bool) {
	for _, registrant := range registrants {
		if _, former := registrant.(Former); former || !asks(registrant) {
			continue
		}
		if lister, ok := registrant.(Lister); ok {
			if rows, ok := lister.List(ctx, env); ok {
				return rows, true
			}
		}
	}
	return nil, false
}

func (r *Registry) serverProbers() []ServerProber {
	var out []ServerProber
	for _, registrant := range r.root().registrants.All() {
		if prober, ok := registrant.(ServerProber); ok {
			out = append(out, prober)
		}
	}
	return out
}

func (r *Registry) endpointListers() []EndpointLister {
	var out []EndpointLister
	for _, registrant := range r.root().registrants.All() {
		if lister, ok := registrant.(EndpointLister); ok {
			out = append(out, lister)
		}
	}
	return out
}

func (r *Registry) endpointEnrichers() []EndpointEnricher {
	var out []EndpointEnricher
	for _, registrant := range r.root().registrants.All() {
		if enricher, ok := registrant.(EndpointEnricher); ok {
			out = append(out, enricher)
		}
	}
	return out
}

func (r *Registry) modelProbers() []ModelProber {
	var out []ModelProber
	for _, registrant := range r.root().registrants.All() {
		if prober, ok := registrant.(ModelProber); ok {
			out = append(out, prober)
		}
	}
	return out
}

// Models is the host's knowledge of the models of every provider: their listings and facts, the models.dev registry, the windows and
// prices providers state, what replies and refusals taught, what requests cost and what accounts may still spend. Each profile keeps its
// own caches in its folder.
type Models struct {
	Registry
	providers *provider.Registry

	mu       sync.Mutex
	profiles map[string]*state
	devs     map[string]*devRegistry
	// kinds caches the kind each address was found to be of.
	kinds map[string]kindOf
	// tally counts what the guards said and were answered in this process.
	tally tally
}

// New returns the host, its settings registered.
func New(cfg *config.Config, providers *provider.Registry) *Models {
	modelsconfig.Register(cfg, providerconfig.PickProvider)
	m := &Models{providers: providers, profiles: map[string]*state{}, devs: map[string]*devRegistry{}}
	m.Registry.host = m
	m.registerGuards(cfg)
	return m
}

// Register adds a registrant. A registry registered into the host reaches it through Host.
func (m *Models) Register(registrant Registrant) {
	m.Registry.Register(registrant)
}

// of returns the in-memory state of the settings' profile, created on first use.
func (m *Models) of(cfg *config.Config) *state {
	dir := cfg.ProfileDir(cfg.Profile())
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.profiles[dir]
	if !ok {
		s = newState(dir)
		m.profiles[dir] = s
	}
	return s
}

// file returns the path of the profile's cache file with the name.
func (s *state) file(name string) string {
	return filepath.Join(s.dir, "cache", name)
}

// env returns what a registrant is asked about the route on the settings' profile.
func (m *Models) env(cfg *config.Config, route provider.Route, refresh bool) *Env {
	return &Env{Host: m, Config: cfg, Route: route, Refresh: refresh}
}

// Spec returns the route's kind as its provider has it, its settings resolved, or the kind as its plugin registers it for a route of no
// provider.
func (m *Models) Spec(route provider.Route) provider.Spec {
	spec, _ := m.providers.RouteSpec(route)
	return spec
}
