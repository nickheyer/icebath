// Package debug collects redacted diagnostic reports, uploads them to registered paste services, and deletes expired pastes.
package debug

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	debugconfig "github.com/nickheyer/icebath/v2/internal/debug/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Service defines an external paste provider for uploading and optionally deleting debug reports.
type Service struct {
	// Service identifier, display title, and host domain.
	Name, Title, Site string
	// Maximum paste size in bytes, or 0 for unlimited. Longer reports fall through to the next service.
	Most int
	// Maps requested retention to the service's supported expiry duration, or nil if deletion handles expiry.
	Expiry func(keep time.Duration) time.Duration
	// Uploads text with optional retention and returns the resulting paste URL.
	Upload func(ctx context.Context, client *http.Client, text string, keep time.Duration) (string, error)
	// Deletes the paste at address, or nil if the service does not support deletion.
	Delete func(ctx context.Context, client *http.Client, address string) error
	// Reports whether address belongs to this paste service.
	Owns func(address string) bool
}

// Services implements Registrant so a Service can register itself.
func (s Service) Services() []Service {
	return []Service{s}
}

type Registrant interface {
	Services() []Service
}

type Registry struct {
	mu          sync.RWMutex
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Debug
}

func (r *Registry) Register(registrant Registrant) {
	r.mu.Lock()
	h := r.host
	r.registrants = append(r.registrants, registrant)
	r.mu.Unlock()
	if nested, ok := registrant.(*Registry); ok && h != nil && nested != &h.Registry {
		nested.bind(h)
	}
}

func (r *Registry) bind(h *Debug) {
	r.mu.Lock()
	r.host = h
	registrants := slices.Clone(r.registrants)
	r.mu.Unlock()
	for _, registrant := range registrants {
		if nested, ok := registrant.(*Registry); ok && nested != &h.Registry {
			nested.bind(h)
		}
	}
}

// Host returns the parent Debug instance for nested registries.
func (r *Registry) Host() *Debug {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.host
}

func (r *Registry) Services() []Service {
	r.mu.RLock()
	registrants := slices.Clone(r.registrants)
	r.mu.RUnlock()
	var services []Service
	for _, registrant := range registrants {
		services = append(services, registrant.Services()...)
	}
	return services
}

// sweepEvery is the background interval for deleting expired pastes.
const sweepEvery = 10 * time.Minute

// Debug coordinates report collection, paste uploads, and scheduled paste deletion.
type Debug struct {
	Registry
	config *config.Config
	// Status provider supplying setup summaries and log paths.
	status *status.Status

	mu sync.Mutex
	// Recently collected report bundles keyed by upload token.
	bundles map[string]Bundle
	// Chat app and toolset registries naming what the public summary may print, nil until handed over.
	apps chatApps
	sets toolsets
}

func New(cfg *config.Config, su *status.Status) *Debug {
	d := &Debug{config: cfg, status: su, bundles: map[string]Bundle{}}
	d.Registry.host = d
	debugconfig.Register(cfg, d.options)
	cfg.Guard(debugconfig.Address, config.Guard{Check: checkAddress})
	return d
}

// Tend periodically sweeps expired pastes until ctx is canceled.
func (d *Debug) Tend(ctx context.Context) error {
	return runner.Every(ctx, func() time.Duration { return sweepEvery }, func(ctx context.Context) error {
		d.Sweep(ctx)
		return nil
	})
}

// Register adds a paste service registrant and binds nested registries to d.
func (d *Debug) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok && nested != &d.Registry {
		nested.bind(d)
	}
	d.Registry.Register(registrant)
}

// options builds config.Option entries for registered paste services.
func (d *Debug) options() []config.Option {
	var options []config.Option
	for _, service := range d.Services() {
		options = append(options, config.Option{Value: service.Name, Title: service.Title, About: service.Site})
	}
	return options
}

// Ordered returns the paste services a share tries in order: only the custom paste server when debug.address sets one, so a report
// meant for it never falls through to a public service, and otherwise the registered services ordered by debug.services, followed by
// any unlisted services.
func (d *Debug) Ordered() []Service {
	if own, ok := d.own(); ok {
		return []Service{own}
	}
	services := d.Services()
	var out []Service
	for _, name := range d.config.GetStringSlice(debugconfig.Services) {
		if i := slices.IndexFunc(services, func(s Service) bool { return strings.EqualFold(s.Name, strings.TrimSpace(name)) }); i >= 0 {
			out = append(out, services[i])
			services = slices.Delete(services, i, i+1)
		}
	}
	return append(out, services...)
}

// owner finds the paste service matching address: the configured custom paste server, or a registered service.
func (d *Debug) owner(address string) (Service, bool) {
	address = strings.TrimSpace(address)
	services := d.Services()
	if own, ok := d.own(); ok {
		services = append([]Service{own}, services...)
	}
	for _, service := range services {
		if service.Owns != nil && service.Owns(address) {
			return service, true
		}
	}
	return Service{}, false
}

// Fate describes how long a paste uploaded to service remains online.
func (d *Debug) Fate(service Service) string {
	keep := d.config.GetDuration(debugconfig.Retention)
	switch {
	case service.Delete != nil:
		return "Pastes on " + service.Title + " are deleted after " + strs.Span(keep) + "."
	case service.Expiry != nil:
		return service.Title + " retains a paste for " + strs.Span(service.Expiry(keep)) + " and cannot delete it sooner."
	}
	return service.Title + " retains pastes permanently and cannot delete them."
}

// Notice returns the pre-upload disclosure explaining destination, contents, and retention, for the full masked report when full is
// set and for the allowlisted public summary otherwise.
func (d *Debug) Notice(full bool) string {
	services := d.Ordered()
	var fates []string
	for _, service := range services {
		fates = append(fates, d.Fate(service))
	}
	tail := ""
	if len(fates) > 0 {
		tail = " " + strings.Join(fates, " ")
	}
	first := "a public paste service, where anyone with the link can read it."
	switch _, own := d.own(); {
	case own:
		first = "your paste server " + services[0].Title + "."
	case len(services) > 1:
		first = services[0].Title + ", or the next service when it fails, where anyone with the link can read it."
	case len(services) == 1:
		first = services[0].Title + ", where anyone with the link can read it."
	}
	if !full {
		return "Nothing has been uploaded yet. Choosing Share uploads the debug summary below to " + first + " Review the preview " +
			"below before sharing. It is built from an allowlist: icebath, Go and system versions, install kind, built-in chat app " +
			"and toolset names in use, configured setting names without values, and warning or error counts by component, failure " +
			"kind, and HTTP status. Log lines, message text, user names or ids, file paths, and setting values are excluded." + tail
	}
	return "Nothing has been uploaded yet. Choosing Share uploads the full report below to " + first + " Review the preview below " +
		"before sharing. Keys, tokens, and passwords are masked first, while recent session text, chat app names and ids, model " +
		"names, error messages, and file paths from this computer may remain visible in the logs. Use /debug without full to share " +
		"only the allowlisted summary." + tail
}
