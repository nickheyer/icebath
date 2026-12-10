package msgraph

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// keepEvery is the retry interval for failed or locked subscription maintenance passes.
const keepEvery = 5 * time.Minute

// Watch reconciles all profiles' subscriptions on schedule or on config/wake changes until ctx is canceled.
func (g *Graph) Watch(ctx context.Context) error {
	// Watch each profile's settings so feature subscription changes trigger immediate reconciliation.
	follows := map[string]func(){}
	defer func() {
		for _, stop := range follows {
			stop()
		}
	}()
	for {
		if names, err := profile.Names(g.config); err == nil {
			for _, name := range names {
				if follows[name] == nil {
					follows[name] = g.config.In(name).Follow(g.Wake)
				}
			}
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
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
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
	for _, name := range names {
		if ctx.Err() != nil {
			return next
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
