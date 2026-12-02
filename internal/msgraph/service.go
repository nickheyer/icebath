package msgraph

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How often the keeper looks at the subscriptions of every profile: often enough that one of the shortest Graph lets last, an hour,
// is renewed in time
const keepEvery = 5 * time.Minute

// Looks after the subscriptions of every profile that keeps any, now, every few minutes and when woken, until the context ends: each
// profile by one icebath of this computer at a time, the others leaving it be
func (g *Graph) Watch(ctx context.Context) error {
	ticker := time.NewTicker(keepEvery)
	defer ticker.Stop()
	for {
		g.pass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-g.wake:
		}
	}
}

// One look at the subscriptions of every profile that keeps any
func (g *Graph) pass(ctx context.Context) {
	names, err := profile.Names(g.config)
	if err != nil {
		return
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		cfg := g.config.In(name)
		if !g.Used(cfg) {
			continue
		}
		release, free, err := fsx.TryLock(keepLock(cfg))
		if err != nil || !free {
			continue
		}
		upkept, err := g.keep(ctx, cfg, false)
		release()
		switch {
		case err != nil && ctx.Err() == nil:
			log.Warn().Err(err).Str("profile", name).Msg("The subscriptions of Microsoft Graph could not be looked after")
		case len(upkept.Problems) > 0:
			log.Warn().Strs("problems", upkept.Problems).Str("profile", name).Msg("Some subscriptions of Microsoft Graph were not kept")
		}
	}
}
