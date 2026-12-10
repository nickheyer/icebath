package promptcache

import (
	"time"
)

// Adaptive caching starts interactive user sessions on startTier (5m) and upgrades to upgradedTier (1h) after the first 5m expiry.
const (
	startTier    = "5m"
	upgradedTier = "1h"
	// upgradeAfter is the idle interval after which the initial 5m cache entry is assumed expired
	upgradeAfter = 300 * time.Second
)

// StartTier initializes the chat's cache tier, starting automatic 1h sessions at 5m until their first pause past 5m.
func (c *Chat) StartTier(auto bool, resolved string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	upgraded := c.adaptive && c.tier == upgradedTier
	c.auto = auto
	c.adaptive = auto && resolved == upgradedTier
	c.tier = resolved
	if c.adaptive {
		c.tier = startTier
		if upgraded {
			c.tier = upgradedTier
		}
	}
}

// Upgrade checks at turn start whether an adaptive interactive chat should switch from 5m to 1h, and returns the active tier.
func (c *Chat) Upgrade(now time.Time, pace Pace) string {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pace = pace
	if !c.adaptive || !c.auto || c.tier == upgradedTier || !pace.Human() {
		return c.tier
	}
	if !c.upgradedBefore() && !c.pausedPastStart(live, now) {
		return c.tier
	}
	c.tier = upgradedTier
	c.host.upgraded.put(c.session, struct{}{})
	return c.tier
}

// Tier returns the currently configured cache tier, or empty if unset.
func (c *Chat) Tier() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tier
}

// Pending reports whether an adaptive chat is still on 5m awaiting its first upgrade to 1h.
func (c *Chat) Pending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.adaptive && c.tier == startTier
}

// upgradedBefore reports whether the session previously upgraded to 1h in memory or in its stored clock.
func (c *Chat) upgradedBefore() bool {
	if _, ok := c.host.upgraded.get(c.session); ok {
		return true
	}
	return c.clock.event != nil && c.clock.event.Requested == upgradedTier
}

// pausedPastStart reports whether the 5m cache expired via edge compaction or inactivity >= upgradeAfter.
func (c *Chat) pausedPastStart(live Witness, now time.Time) bool {
	w := c.clock.window(live)
	if w == nil || w.Refreshed.IsZero() {
		return false
	}
	if c.compacted && (w.Reason == reasonCompacted || w.Reason == reasonRotated) {
		return true
	}
	if Warm(w, now) {
		return false
	}
	return now.Sub(later(w.Refreshed, c.inFlight)) >= upgradeAfter
}

// resetTier reverts an adaptive chat to 5m and clears its upgraded record from the host.
func (c *Chat) resetTier() {
	if c.adaptive {
		c.tier = startTier
	}
	c.host.upgraded.forget(c.session)
}
