// The debug report a person shares when asking for help: the setup summary of the install and the ends of its logs, shown to the person
// exactly as it will leave, uploaded to a paste service with every secret masked, and deleted again once its time is up. Where it goes is
// brought by the paste services registered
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

// A paste service a debug report is shared through, such as paste.rs
type Service struct {
	// Name debug.services orders it by, what a person calls it, and the site its pastes are on
	Name, Title, Site string
	// Most bytes one paste holds there, any for zero: a longer text goes to the next service
	Most int
	// How long the service keeps a paste asked to stay for the time given, nil for one that keeps it until it is deleted
	Expiry func(keep time.Duration) time.Duration
	// Uploads the text, asked to stay for the time given where the service takes that, and gives the address of the paste
	Upload func(ctx context.Context, client *http.Client, text string, keep time.Duration) (string, error)
	// Deletes the paste at the address; nil for a service whose pastes can't be deleted, which stay as long as it keeps them
	Delete func(ctx context.Context, client *http.Client, address string) error
	// Whether the address is of a paste of the service
	Owns func(address string) bool
}

// A paste service is a registrant of itself, so a plugin registers the one it uploads to
func (s Service) Services() []Service {
	return []Service{s}
}

type Registrant interface {
	Services() []Service
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Debug
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins reach the debug reports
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

// How often the pastes whose time is up are deleted while the server runs
const sweepEvery = 10 * time.Minute

// The debug reports of this install: collecting one as it will leave, sharing it through the paste services, and the pastes kept to be
// deleted once their time is up
type Debug struct {
	Registry
	config *config.Config
	// The report of the install, whose setup summary and log files a debug report carries
	status *status.Status

	mu sync.Mutex
	// Reports collected and not shared yet, by their tokens
	bundles map[string]Bundle
}

func New(cfg *config.Config, su *status.Status) *Debug {
	d := &Debug{config: cfg, status: su, bundles: map[string]Bundle{}}
	debugconfig.Register(cfg, d.options)
	return d
}

// The work of the debug reports while icebath runs, which their service does until the context ends: the pastes whose time is up deleted
// every while, as on every call of the reports
func (d *Debug) Tend(ctx context.Context) error {
	return runner.Every(ctx, func() time.Duration { return sweepEvery }, func(ctx context.Context) error {
		d.Sweep(ctx)
		return nil
	})
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (d *Debug) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = d
	}
	d.Registry.Register(registrant)
}

// Paste services as debug.services offers them
func (d *Debug) options() []config.Option {
	var options []config.Option
	for _, service := range d.Services() {
		options = append(options, config.Option{Value: service.Name, Title: service.Title, About: service.Site})
	}
	return options
}

// Paste services in the order they are tried: those debug.services names in its order, then the rest in the order they are registered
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

// Service a paste address is of, false for one of no service registered
func (d *Debug) owner(address string) (Service, bool) {
	address = strings.TrimSpace(address)
	for _, service := range d.Services() {
		if service.Owns != nil && service.Owns(address) {
			return service, true
		}
	}
	return Service{}, false
}

// What becomes of a paste of the service once shared, in a sentence: deleted after the time set, or kept by the service for as long as
// it keeps them
func (d *Debug) Fate(service Service) string {
	keep := d.config.GetDuration(debugconfig.Retention)
	switch {
	case service.Delete != nil:
		return "Pastes on " + service.Title + " are deleted after " + strs.Span(keep) + "."
	case service.Expiry != nil:
		return service.Title + " keeps a paste for " + strs.Span(service.Expiry(keep)) + " and can't delete it sooner."
	}
	return service.Title + " keeps a paste for good and can't delete it."
}

// What a person is told before a report leaves this computer: where it goes, what it may hold that no masking takes out, who can read it,
// and what becomes of it on each service it may go to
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
		"masked before it leaves, but what you and the agent wrote in recent sessions, your names and ids on chat apps, and the paths of " +
		"this computer may be in the logs it holds. " + strings.Join(fates, " ")
}
