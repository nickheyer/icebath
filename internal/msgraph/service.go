package msgraph

import (
	"context"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// keepEvery is the retry interval for failed or locked subscription maintenance passes.
const keepEvery = 5 * time.Minute

// Watch reconciles all profiles' subscriptions on schedule or on config/wake changes until ctx is canceled.
func (g *Graph) Watch(ctx context.Context) error {
	g.mu.Lock()
	g.closed = false
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.closed = true
		follows := g.follows
		g.follows = map[string]func(){}
		lifecycles := g.lifecycles
		g.lifecycles = map[string]*inflight{}
		g.mu.Unlock()
		for _, stop := range follows {
			stop()
		}
		for _, pl := range lifecycles {
			pl.cancel()
		}
		for _, pl := range lifecycles {
			pl.wg.Wait()
		}
	}()
	for {
		// Watch each existing profile's settings so feature subscription changes trigger immediate reconciliation, and evict deleted profiles.
		if names, err := profile.Names(g.config); err == nil {
			var evicted []func()
			g.mu.Lock()
			for name, stop := range g.follows {
				if !slices.Contains(names, name) {
					evicted = append(evicted, stop)
					delete(g.follows, name)
				}
			}
			for _, name := range names {
				if g.follows[name] == nil && !g.stopped[name] {
					g.follows[name] = g.config.In(name).Follow(g.Wake)
				}
			}
			g.mu.Unlock()
			for _, stop := range evicted {
				stop()
			}
		}
		g.mu.Lock()
		shift := g.shifted
		g.mu.Unlock()
		var shifted <-chan struct{}
		if shift != nil {
			shifted = shift()
		}
		var timer *time.Timer
		var due <-chan time.Time
		if next := g.pass(ctx); !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-due:
		case <-g.wake:
		case <-shifted:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// Stop blocks new notifications for named, waits for in-flight requests and lifecycle handlers to finish, and detaches its config watcher.
func (g *Graph) Stop(named string) error {
	g.mu.Lock()
	g.stopped[named] = true
	for g.serving[named] > 0 {
		g.drained.Wait()
	}
	unfollow := g.follows[named]
	delete(g.follows, named)
	pl := g.lifecycles[named]
	delete(g.lifecycles, named)
	delete(g.counts, named)
	g.mu.Unlock()
	if unfollow != nil {
		unfollow()
	}
	if pl != nil {
		pl.cancel()
		pl.wg.Wait()
	}
	return nil
}

// Use clears the stopped mark for named so incoming notifications and subscription upkeep resume.
func (g *Graph) Use(named string) error {
	g.mu.Lock()
	delete(g.stopped, named)
	g.mu.Unlock()
	g.Wake()
	return nil
}

// pass reconciles each active profile once and returns the earliest upcoming renewal timestamp.
func (g *Graph) pass(ctx context.Context) time.Time {
	var next time.Time
	soon := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	names, err := profile.Names(g.config)
	if err != nil {
		return time.Now().Add(keepEvery)
	}
	g.mu.Lock()
	owns := g.owns
	g.mu.Unlock()
	for _, name := range names {
		if ctx.Err() != nil {
			return next
		}
		g.mu.Lock()
		stopped := g.stopped[name]
		g.mu.Unlock()
		if stopped || owns != nil && !owns(name) {
			continue
		}
		cfg := g.config.In(name)
		if !g.Used(cfg) {
			continue
		}
		release, free, err := fsx.TryLock(keepLock(cfg))
		if err != nil || !free {
			soon(time.Now().Add(keepEvery))
			continue
		}
		upkept, err := g.keep(ctx, cfg, false)
		release()
		switch {
		case err != nil && ctx.Err() == nil:
			log.Warn().Err(err).Str("profile", name).Msg("Failed to reconcile Microsoft Graph subscriptions")
		case len(upkept.Problems) > 0:
			log.Warn().Strs("problems", upkept.Problems).Str("profile", name).Msg("Completed Microsoft Graph subscription reconciliation with errors")
		}
		if err != nil || len(upkept.Problems) > 0 {
			soon(time.Now().Add(keepEvery))
		}
		// Retry overdue renewals after keepEvery if this pass did not renew them.
		for _, s := range g.Kept(cfg, "") {
			if !s.Live() {
				continue
			}
			at := s.Expires.Add(-renewIn(cfg, s.Resource, s.Data))
			if !at.After(time.Now()) {
				at = time.Now().Add(keepEvery)
			}
			soon(at)
		}
	}
	return next
}
