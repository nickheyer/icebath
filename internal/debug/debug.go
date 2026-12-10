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
	registrants []Registrant
	// Parent Debug instance when nested, or nil on the root registry.
	host *Debug
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Debug instance for nested registries.
func (r *Registry) Host() *Debug {
	return r.host
}

func (r *Registry) Services() []Service {
	var services []Service
	for _, registrant := range r.registrants {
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
}

func New(cfg *config.Config, su *status.Status) *Debug {
	d := &Debug{config: cfg, status: su, bundles: map[string]Bundle{}}
	d.Registry.host = d
	debugconfig.Register(cfg, d.options)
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
	if nested, ok := registrant.(*Registry); ok {
		nested.host = d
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

// Ordered returns registered paste services ordered by debug.services, followed by any unlisted services.
func (d *Debug) Ordered() []Service {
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

// owner finds the registered paste service matching address.
func (d *Debug) owner(address string) (Service, bool) {
	address = strings.TrimSpace(address)
	for _, service := range d.Services() {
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

// Notice returns the pre-upload disclosure explaining destination, redaction, and retention.
func (d *Debug) Notice() string {
	var fates []string
	for _, service := range d.Ordered() {
		fates = append(fates, d.Fate(service))
	}
	first := "a public paste service,"
	if services := d.Ordered(); len(services) > 1 {
		first = services[0].Title + ", or the next service when it fails,"
	} else if len(services) == 1 {
		first = services[0].Title + ","
	}
	return "This uploads the report below to " + first + " where anyone with the link can read it. Keys, tokens and passwords are " +
		"masked first, but the logs may still contain recent session text, your chat app names and ids, and file paths from " +
		"this computer. " + strings.Join(fates, " ")
}
