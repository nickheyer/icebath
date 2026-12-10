package server

import (
	"cmp"
	"context"
	"slices"
	"time"

	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// prefixGate warms the provider's prompt cache for the subagents of one call. Siblings of a call send the same tools and system prompt, so
// started together each first request would miss the cache and pay for the whole prefix. The gate lets the call's first subagent, the
// leader, start at once and holds the siblings that share its route until the leader's first reply starts, its run ends, or the wait of
// delegation.prefix_stagger_seconds passes, whichever comes first. A cache entry can be read once the reply that writes it starts, so the
// wait is one reply's first token at most. A sibling stopped while it waits never starts.
type prefixGate struct {
	a      *Agent
	leader *child
	// The route the leader's requests take, by its provider, address, model and wire
	route provider.Route
	wait  time.Duration
}

// newPrefixGate returns the gate for the subagents of the call, nil when there is nothing to share: the wait is off, fewer than two
// subagents run, or the leader's route does not cache prompts. The leader is the subagent of the lowest task, which a gate over a call
// always starts at once, so a leader whose route does not cache leaves the call ungated even where later subagents share a route that does
func newPrefixGate(a *Agent, b *batch, running []*child) *prefixGate {
	wait := min(b.cfg.GetDuration(delegationconfig.PrefixStagger), delegationconfig.MaxPrefixStagger)
	if wait <= 0 || len(running) < 2 {
		return nil
	}
	leader := slices.MinFunc(running, func(x, y *child) int { return cmp.Compare(x.index, y.index) })
	route, ok := a.cachedRoute(leader)
	if !ok {
		return nil
	}
	return &prefixGate{a: a, leader: leader, route: route, wait: wait}
}

// follows reports whether the subagent waits for the leader: another subagent whose route caches prompts and is the leader's route
func (g *prefixGate) follows(c *child) bool {
	if g == nil || c == g.leader {
		return false
	}
	route, ok := g.a.cachedRoute(c)
	return ok && route.Provider == g.route.Provider && route.BaseURL == g.route.BaseURL && route.Model == g.route.Model &&
		route.Mode == g.route.Mode
}

// hold waits, before the subagent takes a place to run, until the leader's first reply started or its run ended or the wait passed, and
// reports whether the subagent goes ahead. A subagent that does not follow the leader goes ahead at once. It is false for a subagent
// stopped before or while it waits, and for a call whose context ended. honour is whether the call honours its parent's stop: such a
// call's context is the parent turn's, and a detached unit's context is its own, which ends only when the unit is cancelled, so an
// ended context stops the wait in either case. No lock is held while it waits
func (g *prefixGate) hold(ctx context.Context, c *child, honour bool) bool {
	if !g.follows(c) {
		return true
	}
	select {
	case <-c.stopped:
		return false
	case <-ctx.Done():
		return false
	default:
	}
	timer := time.NewTimer(g.wait)
	defer timer.Stop()
	select {
	case <-g.leader.first:
		return true
	case <-timer.C:
		return true
	case <-c.stopped:
		return false
	case <-ctx.Done():
		return false
	}
}

// cachedRoute returns the route the subagent's next request takes, and whether a session turn of a subagent on that route carries cache
// markers, as what is known of the route's model decides
func (a *Agent) cachedRoute(c *child) (provider.Route, bool) {
	if c == nil || c.r == nil {
		return provider.Route{}, false
	}
	_, route, err := a.current(c.r)
	if err != nil || route.Model == "" {
		return provider.Route{}, false
	}
	key := provider.Route{Provider: route.Provider, BaseURL: route.BaseURL, Model: route.Model, Mode: route.Mode}
	return key, a.transports.CachesPrompts(a.ctx, a.models.Host(), a.settings(c.r), route, sessions.SourceSubagent)
}
