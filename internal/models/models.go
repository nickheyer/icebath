package models

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	pkgregistry "github.com/lotekrelay/icebath/v2/pkg/registry"
)

// Registrant is a model plugin (Lister, Guard, or both). Kinds returns supported provider kinds, or nil for all.
type Registrant interface {
	Kinds() []string
}

// serves reports whether registrant handles kind.
func serves(registrant Registrant, kind string) bool {
	kinds := registrant.Kinds()
	return kinds == nil || slices.Contains(kinds, kind)
}

// Env provides context, config, route, and Models host access to registrants.
type Env struct {
	Host   *Models
	Config *config.Config
	Route  provider.Route
	// Refresh forces registrants to bypass caches and query the provider.
	Refresh bool
}

// Cache returns the path to a named cache file in the active profile.
func (e *Env) Cache(name string) string {
	return e.Host.of(e.Config).file(name)
}

// Registry stores model registrants for a Models host.
type Registry struct {
	registrants pkgregistry.List[Registrant]
	// host is the owning Models instance on the root registry.
	host *Models
	// into redirects nested registries to the root registry.
	into *Registry
}

// Register adds a registrant, flattening nested Registry instances into the root registry.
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

// Kinds returns nil so a nested registry's registrants are queried per their own kinds.
func (r *Registry) Kinds() []string {
	return nil
}

// root returns the root Registry owning all registered components.
func (r *Registry) root() *Registry {
	for r.into != nil {
		r = r.into
	}
	return r
}

// Host returns the Models instance that owns this registry.
func (r *Registry) Host() *Models {
	if r == nil {
		return nil
	}
	return r.root().host
}

// Former is a Lister that handles routes of a specific API mode ahead of kind-specific Listers.
type Former interface {
	Lister
	Format() provider.APIMode
}

// ServerProber identifies an inference server at an unclaimed local endpoint.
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

// list resolves the route's model listing using matching Formers, kind Listers, or host-claiming Listers.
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
	// Wildcard registrants were already queried; re-check only registrants explicitly naming claimed.
	return firstListing(ctx, env, registrants, func(registrant Registrant) bool { return slices.Contains(registrant.Kinds(), claimed) })
}

// firstListing returns rows from the first non-Former Lister matching asks.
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

// Models manages model catalogs, capabilities, context limits, learned facts, pricing, and guards across profiles.
type Models struct {
	Registry
	providers *provider.Registry

	mu       sync.Mutex
	profiles map[string]*state
	devs     map[string]*devRegistry
	// kinds caches detected provider kinds by base URL.
	kinds map[string]kindOf
	// tally tracks guard warning and response counts in this process.
	tally tally
	// told is the startup check that tells which configured models their provider no longer serves (retired.go).
	told telling
}

// New creates a Models host and registers its configuration and built-in guards.
func New(cfg *config.Config, providers *provider.Registry) *Models {
	modelsconfig.Register(cfg, providerconfig.PickProvider)
	m := &Models{providers: providers, profiles: map[string]*state{}, devs: map[string]*devRegistry{}}
	m.Registry.host = m
	m.registerGuards(cfg)
	return m
}

// Register adds a registrant to the Models host.
func (m *Models) Register(registrant Registrant) {
	m.Registry.Register(registrant)
}

// of returns or creates the in-memory state for the active profile.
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

// file returns the path to a named cache file in the profile.
func (s *state) file(name string) string {
	return filepath.Join(s.dir, "cache", name)
}

// env builds an Env for registrant calls.
func (m *Models) env(cfg *config.Config, route provider.Route, refresh bool) *Env {
	return &Env{Host: m, Config: cfg, Route: route, Refresh: refresh}
}

// Spec returns the resolved provider.Spec for route.
func (m *Models) Spec(route provider.Route) provider.Spec {
	spec, _ := m.providers.RouteSpec(route)
	return spec
}
