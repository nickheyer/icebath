package server

import (
	"cmp"
	"context"
	"slices"
	"time"

	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// prefixGate staggers sibling subagents sharing a prompt-caching route so the leader's first reply warms the cache before siblings start.
type prefixGate struct {
	a      *Agent
	leader *child
	// Leader's normalized route key.
	route provider.Route
	wait  time.Duration
}

// newPrefixGate returns a gate for batch when stagger is enabled, at least two subagents run, and the leader's route caches prompts.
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

// follows reports whether c uses the same prompt-caching route as the leader.
func (g *prefixGate) follows(c *child) bool {
	if g == nil || c == g.leader {
		return false
	}
	route, ok := g.a.cachedRoute(c)
	return ok && route.Provider == g.route.Provider && route.BaseURL == g.route.BaseURL && route.Model == g.route.Model &&
		route.Mode == g.route.Mode
}

// hold waits for the leader's first reply or stagger timeout before allowing c to start, returning false if cancelled or stopped.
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

// cachedRoute returns the subagent's route and whether it uses prompt caching.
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
