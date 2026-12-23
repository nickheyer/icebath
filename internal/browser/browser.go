// Package browser manages local Chromium binaries, cloud browser providers, and page-hosting extensions.
package browser

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
)

// Provider defines a cloud browser service controlled via the Chrome DevTools Protocol.
type Provider struct {
	// Config value for browser.cloud_provider that selects this provider.
	Name  string
	Title string
	// Short description for the provider picker.
	About string
	// Config section key for provider-specific settings, or empty if none.
	Section string
	// Environment variables and settings checked for API credentials.
	Keys []Key
	// Auto-detection priority when browser.cloud_provider is automatic (lowest wins, 0 disables).
	Detect int
	// Reports whether the profile has required credentials configured.
	Available func(cfg *config.Config) bool
	// Opens a remote browser session for the task.
	Create func(ctx context.Context, cfg *config.Config, task string) (*Session, error)
	// Closes the remote browser session by ID.
	Close func(ctx context.Context, cfg *config.Config, id string) bool
	// Fetches a URL through the provider's HTTP service when available.
	Fetch func(ctx context.Context, cfg *config.Config, url string, headers map[string]string, timeout time.Duration) (string, error)
	// Pricing description shown to users, or empty if omitted.
	Cost string
	// Probes provider status, live-view URL, and readiness (defaults to Available if nil).
	State func(ctx context.Context, cfg *config.Config) (state, watch string, ready bool)
}

// Key maps an environment variable to its credential prompt, URL, and config setting.
type Key struct {
	Env, Prompt, URL string
	Setting          string
}

// Session represents an open cloud browser session.
type Session struct {
	// Provider session ID used to close the session.
	ID string
	// Human-readable label for logs.
	Name string
	// WebSocket CDP URL for controlling the session.
	CDP string
	// Optional session expiration time.
	Expires time.Time
	// Enabled provider features such as proxies or stealth.
	Features map[string]bool
}

// Page defines a browser extension that manages pages outside CDP (such as Camofox).
type Page struct {
	Name, Title string
	// Config section key for extension-specific settings, or empty if none.
	Section string
	// Reports whether this extension has an active page for task without starting one.
	Has func(cfg *config.Config, task string) bool
	// Evaluates script on task's page, bypassing logging and intermediaries for secret scripts.
	Evaluate func(ctx context.Context, cfg *config.Config, task, script string, secret bool) (any, error)
	// Probes extension status, live-view URL, and readiness (defaults to ready if nil).
	State func(ctx context.Context, cfg *config.Config) (state, watch string, ready bool)
}

type Registrant interface {
	Providers() []Provider
	Pages() []Page
}

// Declared wraps static providers and page extensions.
type Declared struct {
	Services []Provider
	Holders  []Page
}

func (d Declared) Providers() []Provider { return d.Services }

func (d Declared) Pages() []Page { return d.Holders }

type Registry struct {
	registrants []Registrant
	// host is the parent Browser host for nested registries, or nil on the root registry.
	host *Browser
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Providers() []Provider {
	var out []Provider
	for _, registrant := range r.registrants {
		out = append(out, registrant.Providers()...)
	}
	return out
}

func (r *Registry) Pages() []Page {
	var out []Page
	for _, registrant := range r.registrants {
		out = append(out, registrant.Pages()...)
	}
	return out
}

// Live is a Registrant with dynamic providers and pages computed at runtime without starting processes or reading config.
type Live interface {
	Registrant
	Live(profile string) ([]Provider, []Page)
}

// Live returns dynamic providers and pages currently available for profile.
func (r *Registry) Live(profile string) ([]Provider, []Page) {
	var providers []Provider
	var pages []Page
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			brought, held := live.Live(profile)
			providers, pages = append(providers, brought...), append(pages, held...)
		}
	}
	return providers, pages
}

// Returns all registered and dynamic providers and pages for cfg, deduplicated by name.
func (r *Registry) Of(cfg *config.Config) ([]Provider, []Page) {
	providers, pages := r.Providers(), r.Pages()
	taken := map[string]bool{browserconfig.Local: true}
	for _, p := range providers {
		taken[p.Name] = true
	}
	for _, p := range pages {
		taken[p.Name] = true
	}
	brought, held := r.Live(cfg.Profile())
	for _, p := range brought {
		if !taken[p.Name] {
			taken[p.Name] = true
			providers = append(providers, p)
		}
	}
	for _, p := range held {
		if !taken[p.Name] {
			taken[p.Name] = true
			pages = append(pages, p)
		}
	}
	return providers, pages
}

// Host returns the parent Browser host.
func (r *Registry) Host() *Browser {
	return r.host
}

// Browser coordinates cloud providers, page extensions, and local Chromium launches.
type Browser struct {
	Registry
	config   *config.Config
	packages *packages.Packages
	// Kernel verdict on user namespaces for Chromium's sandbox, kept once a standing answer is known.
	userns struct {
		sync.Mutex
		known, blocked bool
	}
	// One-time code requests from the browser vault and the prompts that collect them.
	codes *Codes
}

func New(cfg *config.Config, pm *packages.Packages) *Browser {
	b := &Browser{config: cfg, packages: pm, codes: newCodes()}
	b.Registry.host = b
	browserconfig.Register(cfg, b.options)
	return b
}

// Register adds a registrant and binds nested registries to this host.
func (b *Browser) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = b
	}
	b.Registry.Register(registrant)
}

// options builds config options for browser.cloud_provider from available providers and extensions.
func (b *Browser) options(values *config.Config) []config.Option {
	providers, pages := b.Of(values)
	var options []config.Option
	for _, p := range providers {
		options = append(options, config.Option{Value: p.Name, Title: p.Title, About: p.About})
	}
	for _, p := range pages {
		options = append(options, config.Option{Value: p.Name, Title: p.Title, About: "Pages open in " + p.Title + " using its own tools"})
	}
	return options
}

// Provider returns the static cloud provider registered under name.
func (b *Browser) Provider(name string) (Provider, bool) {
	for _, p := range b.Providers() {
		if p.Name == name {
			return p, true
		}
	}
	return Provider{}, false
}

// Chosen returns the configured provider name in lowercase, or false if set to Automatic.
func Chosen(cfg *config.Config) (string, bool) {
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(browserconfig.CloudProvider)))
	if name == browserconfig.Auto {
		return "", false
	}
	return name, true
}

// UnknownError is returned when browser.cloud_provider specifies an unknown provider.
type UnknownError struct{ Name string }

func (e *UnknownError) Error() string {
	return "The browser setting is " + e.Name + ", which no active plugin or extension provides. Install its plugin in " +
		"/plugins or extension in /extensions, or choose another browser in /browser."
}

// Cloud returns the active cloud provider for cfg, or nil for local browsing.
func (b *Browser) Cloud(cfg *config.Config) (*Provider, error) {
	providers, pages := b.Of(cfg)
	name, chosen := Chosen(cfg)
	if chosen {
		if name == browserconfig.Local || slices.ContainsFunc(pages, func(p Page) bool { return p.Name == name }) {
			return nil, nil
		}
		i := slices.IndexFunc(providers, func(p Provider) bool { return p.Name == name })
		if i < 0 {
			return nil, &UnknownError{Name: name}
		}
		return &providers[i], nil
	}
	detected := slices.DeleteFunc(providers, func(p Provider) bool { return p.Detect == 0 })
	slices.SortStableFunc(detected, func(x, y Provider) int { return x.Detect - y.Detect })
	for _, p := range detected {
		if p.Available != nil && p.Available(cfg) {
			return &p, nil
		}
	}
	return nil, nil
}

// Holder returns the page extension managing an active page for task, or nil for CDP.
func (b *Browser) Holder(cfg *config.Config, task string) *Page {
	_, pages := b.Of(cfg)
	for _, p := range pages {
		if p.Has != nil && p.Has(cfg, task) {
			return &p
		}
	}
	return nil
}

// Place group headings.
const (
	Here     = "On this computer"
	InCloud  = "Cloud services"
	OwnTools = "Browsers with their own tools"
)

// Place describes a browser execution target (local, cloud provider, or extension).
type Place struct {
	Name, Title, About, Section string
	// Group heading (Here, InCloud, or OwnTools).
	Group string
	// Status label and readiness flag.
	State string
	Ready bool
	// True if currently selected for new pages.
	Chosen bool
	// Live-view URL while active, or empty if unavailable.
	Watch string
	// Credential settings outside the provider's own section.
	Keys []string
	// Pricing description, or empty if omitted.
	Cost string
}

// Place state labels.
const (
	Ready     = "Ready"
	NeedsKey  = "Needs an API key"
	NeedsMore = "Needs setup"
	Silent    = "Not answering"
)

// Places returns all available browser targets and their current readiness for cfg.
func (b *Browser) Places(ctx context.Context, cfg *config.Config) []Place {
	cloud, err := b.Cloud(cfg)
	chosen, picked := Chosen(cfg)
	inUse := func(name string) bool {
		switch {
		case picked:
			return chosen == name
		case cloud != nil:
			return cloud.Name == name
		}
		return name == browserconfig.Local && err == nil
	}
	providers, pages := b.Of(cfg)
	places := []Place{{Name: browserconfig.Local, Title: browserconfig.LocalTitle, About: "A browser on this computer", Group: Here, State: Ready,
		Ready: true, Chosen: inUse(browserconfig.Local)}}
	// Probes for configured cloud services and page extensions.
	states := map[int]func(ctx context.Context, cfg *config.Config) (string, string, bool){}
	for _, p := range providers {
		place := Place{Name: p.Name, Title: p.Title, About: p.About, Section: p.Section, Group: InCloud, State: Ready, Ready: true,
			Chosen: inUse(p.Name), Cost: p.Cost}
		if p.Available != nil && !p.Available(cfg) {
			place.State, place.Ready = NeedsMore, false
			for _, key := range p.Keys {
				if strings.TrimSpace(cfg.Variable(key.Env)) == "" && (key.Setting == "" || strings.TrimSpace(cfg.GetString(key.Setting)) == "") {
					place.State = NeedsKey
					break
				}
			}
		} else if p.State != nil {
			states[len(places)] = p.State
		}
		for _, key := range p.Keys {
			if key.Setting != "" && !strings.HasPrefix(key.Setting, p.Section+".") {
				place.Keys = append(place.Keys, key.Setting)
			}
		}
		places = append(places, place)
	}
	for _, p := range pages {
		if p.State != nil {
			states[len(places)] = p.State
		}
		places = append(places, Place{Name: p.Name, Title: p.Title, About: "Pages open in " + p.Title + " using its own tools",
			Section: p.Section, Group: OwnTools, State: Ready, Ready: true, Chosen: inUse(p.Name)})
	}
	return stand(ctx, cfg, places, states)
}

// Timeout for probing place readiness.
const stateWait = 2 * time.Second

// Probes place states concurrently within stateWait, marking timed-out targets as Silent.
func stand(ctx context.Context, cfg *config.Config, places []Place, states map[int]func(ctx context.Context, cfg *config.Config) (string,
	string, bool)) []Place {
	type stood struct {
		at           int
		state, watch string
		ready        bool
	}
	probe, cancel := context.WithTimeout(ctx, stateWait)
	defer cancel()
	answers := make(chan stood, len(states))
	pending := map[int]bool{}
	for i, ask := range states {
		pending[i] = true
		go func() {
			state, watch, ready := ask(probe, cfg)
			answers <- stood{at: i, state: state, watch: watch, ready: ready}
		}()
	}
	for len(pending) > 0 {
		select {
		case a := <-answers:
			places[a.at].State, places[a.at].Watch, places[a.at].Ready = a.state, a.watch, a.ready
			delete(pending, a.at)
		case <-probe.Done():
			for i := range pending {
				places[i].State, places[i].Ready = Silent, false
			}
			return places
		}
	}
	return places
}
