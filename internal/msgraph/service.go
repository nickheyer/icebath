package msgraph

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// keepEvery is how soon the keeper looks again at a profile it could not keep, or another icebath keeps now.
const keepEvery = 5 * time.Minute

// Watch keeps every profile's subscriptions until the context ends, one icebath on this computer per profile at a time.
// It sleeps until the first renewal is due, and Wake or a settings change wakes it.
func (g *Graph) Watch(ctx context.Context) error {
	// Each profile's settings wake the keeper when they change, because a feature's wants follow them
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

// pass keeps each profile's subscriptions once. It returns when the next look is due, or zero while no look is due.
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
			log.Warn().Err(err).Str("profile", name).Msg("The Microsoft Graph subscriptions could not be maintained")
		case len(upkept.Problems) > 0:
			log.Warn().Strs("problems", upkept.Problems).Str("profile", name).Msg("Some Microsoft Graph subscriptions could not be maintained")
		}
		if err != nil || len(upkept.Problems) > 0 {
			soon(time.Now().Add(keepEvery))
		}
		// A renewal due now that this pass did not make waits keepEvery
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
