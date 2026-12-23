package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Upcoming names an active loop or heartbeat of cfg's profile, which wakes its session on its own, so an idle server stays up for it
// rather than exiting before the wakeup. A loop file that cannot be read returns its error, which keeps the server up too.
func (l *Loops) Upcoming(_ context.Context, cfg *config.Config) (string, error) {
	sets, err := l.storeOf(cfg).Load()
	if err != nil {
		return "", err
	}
	for _, set := range sets {
		switch {
		case set.Loop != nil && set.Loop.Status == active:
			return "an active loop of the profile " + cfg.Profile(), nil
		case set.Heartbeat != nil && set.Heartbeat.Status == active && set.Heartbeat.Interval > 0:
			return "an active heartbeat of the profile " + cfg.Profile(), nil
		}
	}
	return "", nil
}
