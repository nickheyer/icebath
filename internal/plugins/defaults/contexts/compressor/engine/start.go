package engine

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// startNotices is the state file recording which Provider start threshold notices have been shown for the profile.
const startNotices = "provider_start_notices.json"

// startChange captures a threshold change applied by Provider start (settings threshold vs active threshold).
type startChange struct {
	provider, model string
	without, with   int
}

// notified maps provider -> model -> [settingsThreshold, activeThreshold].
type notified map[string]map[string][2]int

// sharePercent returns the compaction trigger fraction for the model (modelThresholds > provider Start > settings Start at).
func (c *compressor) sharePercent(provided bool) float64 {
	percent := c.s.threshold
	if provided && c.s.providerStart && c.start > 0 && c.start <= 1 {
		percent = c.start
	}
	return resolveModelThreshold(c.route.Model, c.s.modelThresholds, percent, c.route.Provider)
}

// triggerAt computes the token threshold from percent, clamped by Token cap and any smaller summary model window.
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

// moved returns the threshold without Provider start and whether Provider start altered the active threshold.
func (c *compressor) moved() (int, bool) {
	if !c.s.providerStart || c.start <= 0 {
		return 0, false
	}
	without := c.triggerAt(c.sharePercent(false))
	return without, without != c.threshold
}

// announce returns a pending Provider start notice for this model if enabled and not yet announced. Caller must hold c.mu.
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

// tellStart notifies the user once per profile, provider, model, and threshold pair when Provider start changes the trigger.
func (c *compressor) tellStart(change startChange, cfg *config.Config, notify func(string)) {
	if notify == nil || cfg == nil || !recordStart(cfg, change) {
		return
	}
	notify(fmt.Sprintf("Sessions on %s are summarized at %s tokens instead of %s because Provider start applies the provider's threshold. "+
		"Turn off Provider start in /settings under Long sessions › Summaries to use the Start at threshold instead.", change.model,
		strs.Thousands(change.with), strs.Thousands(change.without)))
}

// recordStart persists a Provider start notice and reports whether it is new; persistence failures still return true.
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
		log.Debug().Err(err).Str("path", path).Msg("Failed to persist Provider start notice")
		return true
	}
	return fresh
}
