package runner

import (
	"context"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Nothing keeps routes services post events to, so a feature that has a service send it events can't subscribe
var ErrNoRoutes = errors.New("Nothing here takes events services post, so nothing can subscribe to them. Turn on the webhooks plugin.")

// A route services post events to that a feature keeps, such as the subscription of an event of an MCP server: the feature that keeps it
// takes what comes to it
type Route struct {
	// Name among the routes of the profile: lower case letters, digits, hyphens and underscores
	Name string
	// Feature that keeps it, as its Taker names itself
	Owner       string
	Description string
	// Secret the service signs what it posts with, such as a Standard Webhooks whsec_ secret
	Secret string
	// Places the result of each run goes, a comma list, the run's session alone when empty
	Deliver string
	// It takes nothing while off
	Disabled bool
	Created  time.Time
}

// Registrant that keeps the routes services post events to: the webhooks
type Router interface {
	// Address services post to the route of the name of the profile at, and why a service outside this computer can't reach it, a sentence,
	// empty when it can
	Address(cfg *config.Config, name string) (address, unreachable string)
	// Makes the route or changes it; a route given no secret keeps the one it has
	Keep(ctx context.Context, cfg *config.Config, route Route) error
	// Takes the route of the name out, with what it kept of the posts it took; false when there was none
	Drop(ctx context.Context, cfg *config.Config, name string) (bool, error)
	// Routes of the profile the owner keeps, by name
	Kept(cfg *config.Config, owner string) ([]Route, error)
}

// What a feature makes of a post to one of its routes: an answer to the service, or the run of what it told of
type Taken struct {
	// Answer to the service and its status, for a post that is answered and runs nothing, such as a check that the route answers
	Code   int
	Answer map[string]any
	// Id that makes a post sent again the same, so it runs once; the service's own when empty
	ID string
	// What the run is sent, and what its transcript shows in its place
	Text, Display string
	// The route goes: the service ended what it posted. Tell, when not empty, is delivered to the route's places first
	Ended bool
	Tell  string
}

// Registrant that takes what services post to the routes it keeps
type Taker interface {
	// Owner name its routes carry
	Owns() string
	// What to make of a post to one of its routes, signed with its secret and taken as the profile's
	Take(ctx context.Context, cfg *config.Config, route Route, payload any) Taken
}

// What keeps the routes services post events to, ErrNoRoutes when nothing does
func (r *Runner) Router() (Router, error) {
	router, ok := capability[Router](&r.Registry)
	if !ok {
		return nil, ErrNoRoutes
	}
	return router, nil
}

// The feature that takes what comes to the routes of the owner, false when none does
func (r *Runner) Taker(owner string) (Taker, bool) {
	for _, registrant := range r.all() {
		if taker, ok := registrant.(Taker); ok && taker.Owns() == owner {
			return taker, true
		}
	}
	return nil, false
}
