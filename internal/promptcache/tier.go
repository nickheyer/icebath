package promptcache

import (
	"time"
)

// Under the automatic cache duration a person's chat asks for startTier until its first entry expires and for upgradedTier from then on:
// an hour long write costs more and pays only across a pause longer than the short entry lives
const (
	startTier    = "5m"
	upgradedTier = "1h"
	// upgradeAfter is the pause since the cache was last touched, keep-alives included, after which the short entry is gone
	upgradeAfter = 300 * time.Second
)

// StartTier sets the tier the chat asks for: resolved, the tier the session's source picks, except that under the automatic duration a
// 1h pick starts on 5m and moves to 1h at the chat's first pause past its 5m entry. A chat that already moved keeps 1h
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

// Upgrade is the start of a turn: an adaptive chat a person types into still on 5m asks for 1h from now on when its session moved before,
// in this process or by the tier its stored clock last asked, or when this turn finds its 5m entry expired. It returns the tier the
// chat's requests ask for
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

// Tier returns the tier the chat's requests ask for, empty when the chat never set one
func (c *Chat) Tier() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tier
}

// Pending reports an adaptive chat still on 5m, which moves to 1h once its 5m cache first expires
func (c *Chat) Pending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.adaptive && c.tier == startTier
}

// upgradedBefore reports a session that already asks for 1h: remembered by the host, or its clock was last written by a 1h request, so
// 1h markers match what is cached
func (c *Chat) upgradedBefore() bool {
	if _, ok := c.host.upgraded.get(c.session); ok {
		return true
	}
	return c.clock.event != nil && c.clock.event.Requested == upgradedTier
}

// pausedPastStart reports that no warm 5m entry matches the next prompt: an edge compaction of this idle stretch rewrote the prompt, or
// the clock guarantees nothing and the cache was last touched, a keep-alive awaiting its reply included, at least upgradeAfter ago. A chat
// that never touched a cache has not paused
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

// resetTier starts an adaptive chat on 5m again, and its session is no longer remembered as moved
func (c *Chat) resetTier() {
	if c.adaptive {
		c.tier = startTier
	}
	c.host.upgraded.forget(c.session)
}
