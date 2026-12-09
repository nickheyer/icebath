package gateway

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shortest and longest natural pause before a file of a reply
const (
	naturalLeast = 800 * time.Millisecond
	naturalMost  = 2500 * time.Millisecond
)

// Profiles this process already warned that their shortest pause before a file is longer than their longest
var paceWarned sync.Map

// delayRange returns the shortest and longest pause before each file of a reply the profile's pacing gives: none while it is off, the
// natural range, or the custom range, which falls back to the natural range with one warning per profile while its shortest is longer
// than its longest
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
				Msg("The shortest pause before a file of a reply is longer than the longest, so replies take the natural pause")
		}
		return naturalLeast, naturalMost
	}
	return 0, 0
}

// pace draws the one pause that each file of a reply waits, 0 for none
func (l *Link) pace() time.Duration {
	least, most := delayRange(l.Config)
	if most <= 0 {
		return 0
	}
	return least + rand.N(most-least+1)
}

// paced waits the pause and returns at once for none, or with the context's error when the context ends first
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
