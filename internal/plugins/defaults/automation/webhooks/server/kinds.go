package server

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
)

// The kind a webhook is of when it names none: the signed events services post to its address
const Signed = "signed"

// How the events of a webhook reach it and prove themselves, and what that asks of the webhook
type Kind struct {
	// Lower case word a webhook keeps and the screens pick it by, such as signed or graph
	Name string
	// What a user calls it, and what it takes, a phrase
	Title, About string
	// A user is given the webhook's secret to hand to the service that posts, and its events are posted to its address at the listener.
	// A kind whose events come another way keeps the secret to icebath, which signs what it carries to the icebath that runs the profile
	Posted bool
	// Checks what the kind asks of a webhook about to be saved, filling in what it leaves to icebath. nil for nothing more
	Check func(ctx context.Context, cfg *config.Config, hook *Hook) error
	// Where the webhook takes its events, as a user is told. nil for its address at the listener
	Address func(cfg *config.Config, hook *Hook) string
	// Has what the kind keeps outside the webhooks follow a webhook of the name saved, changed or removed. nil for none
	Changed func(ctx context.Context, cfg *config.Config, name string)
	// What the agent is sent for an event: the webhook's prompt filled in, and the event whole as data. nil for the prompt of every webhook
	Prompt func(hook *Hook, payload any, event string) string
	// Lines a user reads of the webhook beside its address, such as what it subscribes to. nil for none
	Detail func(cfg *config.Config, hook *Hook) []string
	// Puts what the kind keeps for the webhook right now, such as its subscriptions, saying what it did. nil for a kind with nothing to
	// keep
	Renew func(ctx context.Context, cfg *config.Config, hook *Hook) (string, error)
}

// What brings kinds of webhook: the signed events of today, and the kinds that take events another way, such as Microsoft Graph's
type Registrant interface {
	Kinds() []Kind
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Service
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Every kind of webhook the registrants bring, in the order they were registered
func (r *Registry) Kinds() []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		kinds = append(kinds, registrant.Kinds()...)
	}
	return kinds
}

// Host the registry is nested in, through which a kind reaches the webhooks
func (r *Registry) Host() *Service {
	return r.host
}

// The kind of the name, the signed events for none. false for a name no registrant brings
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

// The kind of the webhook, which a webhook of a kind no longer brought keeps the signed events of
func (r *Registry) of(hook *Hook) Kind {
	kind, _ := r.kind(hook.Kind)
	return kind
}

// The template filled in from the event as the prompt of every webhook is: each {dotted.field} as that field of the payload, {event_type}
// as the type of the event and {__raw__} as the payload whole
func Fill(template string, payload any, event string) string {
	return fill(template, payload, event, "null")
}

// Shown gives the value as JSON the agent reads, within the model's context budget for a webhook event.
func Shown(value any) string {
	return dumped(value, eventBudget)
}

// The webhooks of the profile, by name, the routes the settings declare among them
func (s *Service) Load(cfg *config.Config) (map[string]*Hook, error) {
	return s.routes(context.Background(), cfg)
}

// Carries an event a kind took another way to the webhook of the name, signed with the webhook's secret as icebath signs its own, to the
// icebath that runs the profile, this one when none does. What the webhook answered. The event goes the way of every event: the list of
// events, the filters, the run and where it is delivered
func (s *Service) Carry(ctx context.Context, cfg *config.Config, name, event, id string, body []byte) (int, map[string]any) {
	hooks, err := s.routes(ctx, cfg)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": "The webhooks could not be read."}
	}
	hook := hooks[normalName(name)]
	if hook == nil {
		return http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "There is no webhook " + name + "."}
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("User-Agent", "icebath")
	header.Set(icebathEvent, event)
	header.Set(icebathDelivery, id)
	hooksig.Sign(hooksig.Icebath, header, body, hook.Secret, time.Now())
	return s.route(ctx, cfg, hook.Name, header, body, true)
}
