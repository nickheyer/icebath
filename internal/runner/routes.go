package runner

import (
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// ErrNoRoutes indicates that no webhook router is registered to receive service events.
var ErrNoRoutes = errors.New("Service events cannot be received here, so subscriptions are unavailable. Enable the webhooks plugin.")

// Route defines an incoming webhook event route managed by a Taker feature.
type Route struct {
	// Name is the profile-scoped route identifier (lowercase letters, digits, hyphens, and underscores).
	Name string
	// Owner identifies the Taker handling this route.
	Owner       string
	Description string
	// Secret is the signing key used to verify incoming requests (for example, a Standard Webhooks whsec_ secret).
	Secret string
	// Deliver is a comma-separated list of target addresses, defaulting to the run's session when empty.
	Deliver string
	// Disabled stops the route from accepting events.
	Disabled bool
	Created  time.Time
}

// Router manages webhook routes for incoming service events.
type Router interface {
	// Address returns the URL for the named route and an explanation if it is unreachable from outside this machine.
	Address(cfg *config.Config, name string) (address, unreachable string)
	// Keep creates or updates a route, preserving the existing secret if Secret is empty.
	Keep(ctx context.Context, cfg *config.Config, route Route) error
	// Drop deletes the named route and returns whether it existed.
	Drop(ctx context.Context, cfg *config.Config, name string) (bool, error)
	// Kept returns all routes owned by owner in the profile, sorted by name.
	Kept(cfg *config.Config, owner string) ([]Route, error)
}

// Taken is the result of processing an incoming event on a Route.
type Taken struct {
	// Code and Answer send an immediate HTTP response without starting a run (for example, a challenge verification).
	Code   int
	Answer map[string]any
	// ID deduplicates redelivered events, defaulting to the service's own ID when empty.
	ID string
	// Text is the prompt sent to the run, and Display overrides it in the transcript.
	Text, Display string
	// Ended indicates the service terminated the subscription. If Tell is non-empty, it is delivered to the route targets first.
	Ended bool
	Tell  string
}

// Taker handles incoming events for routes it owns.
type Taker interface {
	// Owns returns the owner identifier stamped on this Taker's routes.
	Owns() string
	// Take processes a verified payload received on route.
	Take(ctx context.Context, cfg *config.Config, route Route, payload any) Taken
}

// Router returns the registered Router, or ErrNoRoutes if unavailable.
func (r *Runner) Router() (Router, error) {
	router, ok := capability[Router](&r.Registry)
	if !ok {
		return nil, ErrNoRoutes
	}
	return router, nil
}

// Taker returns the registered Taker for owner, or false if none is registered.
func (r *Runner) Taker(owner string) (Taker, bool) {
	for _, registrant := range r.all() {
		if taker, ok := registrant.(Taker); ok && taker.Owns() == owner {
			return taker, true
		}
	}
	return nil, false
}
