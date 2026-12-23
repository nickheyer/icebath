package gateway

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// naturalLeast and naturalMost define the default delay range before sending reply attachments.
const (
	naturalLeast = 800 * time.Millisecond
	naturalMost  = 2500 * time.Millisecond
)

// paceWarned tracks profiles already warned about an inverted custom delay range.
var paceWarned sync.Map

// delayRange returns the configured min and max attachment delay for cfg, falling back to natural on invalid custom bounds.
func delayRange(cfg *config.Config) (least, most time.Duration) {
	switch cfg.GetString(gatewayconfig.HumanDelayMode) {
	case gatewayconfig.DelayNatural:
		return naturalLeast, naturalMost
	case gatewayconfig.DelayCustom:
		least, most = cfg.GetDuration(gatewayconfig.HumanDelayMin), cfg.GetDuration(gatewayconfig.HumanDelayMax)
		if least <= most {
			return least, most
		}
		if _, warned := paceWarned.LoadOrStore(cfg.Profile(), true); !warned {
			log.Warn().Str("profile", cfg.Profile()).Str(gatewayconfig.HumanDelayMin, strs.Span(least)).
				Str(gatewayconfig.HumanDelayMax, strs.Span(most)).
				Msg("HumanDelayMin exceeds HumanDelayMax; using natural delay range")
		}
		return naturalLeast, naturalMost
	}
	return 0, 0
}

// pace returns a random attachment delay within the profile's configured range, or 0 if disabled.
func (l *Link) pace() time.Duration {
	least, most := delayRange(l.Config)
	if most <= 0 {
		return 0
	}
	return least + rand.N(most-least+1)
}

// paced sleeps for wait or returns ctx.Err() if canceled.
func paced(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
