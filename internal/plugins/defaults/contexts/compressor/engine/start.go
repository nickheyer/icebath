package engine

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// startNotices is the file in the profile's state folder that records the Provider start notices that the profile received.
const startNotices = "provider_start_notices.json"

// startChange is one change that Provider start made to a model's trigger: the trigger in tokens that the settings give, and the trigger
// in force.
type startChange struct {
	provider, model string
	without, with   int
}

// notified maps a provider and then a model to the two triggers in the profile's last notice for that model. The trigger from the settings
// comes first.
type notified map[string]map[string][2]int

// sharePercent returns the window share that starts a summary for the session's model. The Start per model table wins. The share at which
// the provider wants the session compacted comes next when provided is set, Provider start is on and the provider states a share, and Start
// at is last.
func (c *compressor) sharePercent(provided bool) float64 {
	percent := c.s.threshold
	if provided && c.s.providerStart && c.start > 0 && c.start <= 1 {
		percent = c.start
	}
	return resolveModelThreshold(c.route.Model, c.s.modelThresholds, percent, c.route.Provider)
}

// triggerAt returns the trigger in tokens for a window share, limited by the Token cap and the summary model's window.
func (c *compressor) triggerAt(percent float64) int {
	threshold := thresholdTokens(c.window, effectivePercent(c.window, percent), c.reserve)
	if limit := c.cap(); limit > 0 && limit < threshold {
		threshold = limit
	}
	if c.auxCeiling > 0 && c.auxCeiling < threshold {
		threshold = c.auxCeiling
	}
	return threshold
}

// moved returns the trigger that the settings give without Provider start, and whether Provider start changed the trigger in force.
func (c *compressor) moved() (int, bool) {
	if !c.s.providerStart || c.start <= 0 {
		return 0, false
	}
	without := c.triggerAt(c.sharePercent(false))
	return without, without != c.threshold
}

// announce returns the change Provider start made to the trigger for the session's model that the user may not have heard of yet, nil for
// none. tellStart tells it once the lock is let go. Called with the lock held
func (c *compressor) announce() *startChange {
	without, ok := c.moved()
	if !ok || !c.s.enabled || !c.s.startNotice || c.notify == nil || c.env == nil || c.env.Config == nil {
		return nil
	}
	change := startChange{provider: c.route.Provider, model: c.route.Model, without: without, with: c.threshold}
	if change == c.announced {
		return nil
	}
	c.announced = change
	return &change
}

// tellStart notifies the user of a change Provider start made to the trigger. The profile gets one notice for each provider, model and pair
// of triggers, in the first session with that change. Called without the lock
func (c *compressor) tellStart(change startChange, cfg *config.Config, notify func(string)) {
	if notify == nil || cfg == nil || !recordStart(cfg, change) {
		return
	}
	notify(fmt.Sprintf("Sessions on %s are summarized at %s tokens instead of %s because Provider start applies the provider's threshold. "+
		"Turn off Provider start in /settings under Long sessions › Summaries to use the Start at threshold instead.", change.model,
		strs.Thousands(change.with), strs.Thousands(change.without)))
}

// recordStart records the change in the profile's notices and reports whether the change is new to the profile. A change that can't be
// recorded counts as new, so the session still gets its notice.
func recordStart(cfg *config.Config, change startChange) bool {
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "state", startNotices)
	triggers := [2]int{change.without, change.with}
	if told, err := fsx.ReadJSON[notified](path); err == nil && told[change.provider][change.model] == triggers {
		return false
	}
	fresh := false
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		told := notified{}
		if json.Unmarshal(old, &told) != nil || told == nil {
			told = notified{}
		}
		if told[change.provider][change.model] == triggers {
			return old, nil
		}
		fresh = true
		if told[change.provider] == nil {
			told[change.provider] = map[string][2]int{}
		}
		told[change.provider][change.model] = triggers
		data, err := json.MarshalIndent(told, "", "  ")
		return append(data, '\n'), err
	})
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("A Provider start notice could not be recorded")
		return true
	}
	return fresh
}
