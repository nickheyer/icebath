package server

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

// Signed is the default webhook kind for signed HTTP POST events.
const Signed = "signed"

// Kind defines how a webhook receives and verifies events.
type Kind struct {
	// Lowercase identifier stored on the hook and reported to clients (for example, signed or graph).
	Name string
	// Display title and short description.
	Title, About string
	// Posted is true when external senders POST directly to the listener using the hook secret.
	Posted bool
	// Changes lists the change types a hook of this kind may limit itself to (Hook.Changes), nil when the kind takes none.
	Changes []string
	// Check validates a hook before saving and populates derived fields, nil if no extra validation is needed.
	Check func(ctx context.Context, cfg *config.Config, hook *Hook) error
	// Address returns the display URL for the webhook, nil to use the default listener URL.
	Address func(cfg *config.Config, hook *Hook) string
	// Changed syncs external state when a hook is created, updated, or removed, nil if unused.
	Changed func(ctx context.Context, cfg *config.Config, name string)
	// Prompt builds the agent prompt for an event, nil to use the default template rendering.
	Prompt func(hook *Hook, payload any, event string) string
	// Detail returns extra status lines of the webhook (Hook.details), nil if none.
	Detail func(cfg *config.Config, hook *Hook) []string
	// Watched returns the files whose changes move the Detail lines of cfg's webhooks of this kind, so a watch of the webhook list hears
	// them. Nil when the details come from nothing on disk.
	Watched func(cfg *config.Config) []string
	// Renew refreshes external state such as subscriptions and returns a status message, nil if unsupported.
	Renew func(ctx context.Context, cfg *config.Config, hook *Hook) (string, error)
}

// Registrant supplies webhook kinds to the registry.
type Registrant interface {
	Kinds() []Kind
}

type Registry struct {
	registrants []Registrant
	// Enclosing service, nil on the top-level registry.
	host *Service
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Kinds returns all registered webhook kinds in registration order.
func (r *Registry) Kinds() []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		kinds = append(kinds, registrant.Kinds()...)
	}
	return kinds
}

// Host returns the enclosing webhook service.
func (r *Registry) Host() *Service {
	return r.host
}

// kind looks up a registered kind by name, defaulting empty names to Signed.
func (r *Registry) kind(name string) (Kind, bool) {
	if name == "" {
		name = Signed
	}
	kinds := r.Kinds()
	if i := slices.IndexFunc(kinds, func(k Kind) bool { return k.Name == name }); i >= 0 {
		return kinds[i], true
	}
	return Kind{Name: name, Title: name, Posted: true}, false
}

// of returns the kind for hook, falling back to Signed if unregistered.
func (r *Registry) of(hook *Hook) Kind {
	kind, _ := r.kind(hook.Kind)
	return kind
}

// Fill expands template placeholders ({dotted.field}, {event_type}, {__raw__}) from payload.
func Fill(template string, payload any, event string) string {
	return fill(template, payload, event, "null")
}

// Shown formats value as indented JSON within the webhook event context budget.
func Shown(value any) string {
	return dumped(value, eventBudget)
}

// Load returns all webhooks for the profile, including declared routes.
func (s *Service) Load(cfg *config.Config) (map[string]*Hook, error) {
	return s.routes(context.Background(), cfg)
}

// Carry signs and routes an internal event to the named webhook through the active runner for the profile.
func (s *Service) Carry(ctx context.Context, cfg *config.Config, name, event, id string, body []byte) (int, map[string]any) {
	hooks, err := s.routes(ctx, cfg)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": "Failed to load webhooks."}
	}
	hook := hooks[normalName(name)]
	if hook == nil {
		return http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "Webhook " + name + " was not found."}
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("User-Agent", "icebath")
	header.Set(icebathEvent, event)
	header.Set(icebathDelivery, id)
	hooksig.Sign(hooksig.Icebath, header, body, hook.Secret, time.Now())
	return s.route(ctx, cfg, hook.Name, header, body, true)
}
