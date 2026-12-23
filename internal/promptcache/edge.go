package promptcache

import (
	"cmp"
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
)

const (
	// CompactShare is the minimum fraction of the compaction threshold required for cache-edge compaction
	CompactShare = 0.5
	// Trigger is the compaction trigger label for cache-edge compactions
	Trigger = "cache_expiry"
	// Budget is the maximum number of idle keep-alives per user message
	Budget = 3
)

// Cache-edge actions returned by Claim and executed by Owner.Act.
const (
	Compact = "compact"
	Offload = "offload"
)

const due = "due"

// Edge represents the current cache-edge decision: Action ("compact", "offload", or "") and per-action status ("due" or skip reason).
type Edge struct {
	Action, Compact, Offload string
}

// Pace describes session pacing flags (Delegate, Side, Skip, Finite) and the request Source.
type Pace struct {
	Delegate, Side, Skip, Finite bool
	Source                       string
}

// Human reports whether the session is an interactive user session eligible for long cache warming.
func (p Pace) Human() bool {
	if p.Delegate || p.Side || p.Skip || p.Finite {
		return false
	}
	// Only interactive human sources resolve to CacheLong under automatic TTL.
	return (*transport.Registry)(nil).CacheTime(nil, &provider.Request{Source: p.Source}, provider.Route{}) == transportconfig.CacheLong
}

// Size supplies context and compressor metrics from the owner for cache-edge decisions.
type Size struct {
	// Enabled indicates compression is active; Holder indicates the runtime manages context itself
	Enabled, Holder bool
	// Threshold is the compaction token threshold; Context is the latest request token count
	Threshold, Context int
	// Rough is the current rough token count; Baseline is the post-compaction size (0 if uncompacted); Floor is the required growth before re-compacting
	Rough, Baseline, Floor int
	// Blocked is the compressor block reason, or empty if unblocked
	Blocked string
}

// spent records an exhausted keep-alive budget with the scheduled compaction check time, entry TTL, and witness.
type spent struct {
	due     time.Time
	life    time.Duration
	witness Witness
}

// Decision evaluates the current cache-edge action without latching it. Set releasing when the owner is releasing the chat.
func (c *Chat) Decision(releasing bool, now time.Time, size Size, pace Pace) Edge {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pace = pace
	return c.decide(releasing, now, &size, pace, live)
}

// Claim evaluates and latches the cache-edge action once per idle stretch, stopping active keep-alives when releasing triggers Compact.
func (c *Chat) Claim(releasing bool, now time.Time, size Size, pace Pace) string {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pace = pace
	action := c.decide(releasing, now, &size, pace, live).Action
	switch action {
	case Compact:
		if releasing {
			c.stop("owner releasing session for compaction", true)
		}
		c.spent, c.compacted = nil, true
	case Offload:
		c.offloaded = true
	}
	c.plan()
	return action
}

// IsCold reports whether rewriting c's history will not invalidate a live cache.
func IsCold(c *Chat, now time.Time) bool {
	window, inFlight := c.Snapshot()
	return coldAt(window, inFlight, now)
}

// decide evaluates compaction and offload readiness; a nil size omits owner-supplied context and compressor checks.
func (c *Chat) decide(releasing bool, now time.Time, size *Size, pace Pace, live Witness) Edge {
	window := c.clock.window(live)
	compact := c.compaction(releasing, now, size, pace, live, window)
	offload := "compaction_due"
	if compact != due {
		offload = c.offload(now, size, window)
	}
	edge := Edge{Compact: compact, Offload: offload}
	if compact == due {
		edge.Action = Compact
	} else if offload == due {
		edge.Action = Offload
	}
	return edge
}

// compaction returns "due" if the session is eligible for cache-edge compaction, or the reason why it is skipped.
func (c *Chat) compaction(releasing bool, now time.Time, size *Size, pace Pace, live Witness, window *Window) string {
	ended := c.spent
	if ended == nil && releasing && c.run != nil {
		ended = &spent{due: now, life: c.run.life, witness: c.run.witness}
	}
	if ended == nil {
		if c.compacted {
			return "compacted_this_stretch"
		}
		return "budget_not_spent"
	}
	at := ended.due
	if releasing && now.Before(at) {
		at = now
	}
	reason := sessionGate(size, pace)
	if reason == "" {
		reason = windowGate(at, ended.witness, live, window, now)
	}
	if reason == "" && size != nil && size.Baseline > 0 && size.Rough <= size.Baseline+size.Floor {
		reason = "no_growth"
	}
	return cmp.Or(reason, due)
}

// sessionGate returns the block reason if session settings or pace prevent compaction, or empty if eligible.
func sessionGate(size *Size, pace Pace) string {
	switch {
	case size != nil && !size.Enabled:
		return "disabled"
	case size != nil && size.Holder:
		return "runtime_context"
	case !pace.Human():
		return "machine_paced"
	case size != nil && (size.Threshold <= 0 || float64(size.Context) < CompactShare*float64(size.Threshold)):
		return "small_context"
	case size != nil:
		return size.Blocked
	}
	return ""
}

// windowGate checks timing, window confidence, and witness continuity for compaction.
func windowGate(at time.Time, witness, live Witness, window *Window, now time.Time) string {
	switch {
	case now.Before(at):
		return "not_yet"
	case window == nil || window.Confidence != Proven && window.Confidence != Declared:
		return "window_not_proven"
	case live != witness:
		return "context_changed"
	}
	return ""
}

// offload returns "due" when the chat is idle with a cold cache and has not yet offloaded this stretch.
func (c *Chat) offload(now time.Time, size *Size, window *Window) string {
	switch {
	case c.offloaded:
		return "offloaded_this_stretch"
	case c.run != nil:
		return "still_warming"
	case size != nil && !size.Enabled:
		return "disabled"
	case coldAt(window, c.inFlight, now):
		return due
	}
	return "not_cold"
}

// plan schedules the earliest unattempted edge trigger (budget expiry, window expiry, or route move). Callers must hold c.mu.
func (c *Chat) plan() {
	if c.dropped {
		c.host.drop(c.edge)
		c.edge = nil
		return
	}
	var when time.Time
	if c.spent != nil && c.spent != c.tried {
		when = c.spent.due
	}
	if e := c.clock.event; e != nil && !c.offloaded && c.run == nil && (e.Confidence == Proven || e.Confidence == Declared) &&
		!e.Estimated.IsZero() && !e.Estimated.Equal(c.triedCold) && (when.IsZero() || e.Estimated.Before(when)) {
		when = e.Estimated
	}
	// Trigger offload immediately when the session moves off its cached route.
	if c.moved && !c.triedMoved && !c.offloaded && c.run == nil {
		when = time.Now()
	}
	if c.edge != nil {
		if !when.IsZero() && c.edge.when.Equal(when) {
			return
		}
		c.host.drop(c.edge)
		c.edge = nil
	}
	if !when.IsZero() {
		c.edge = c.host.at(when, c.edged)
	}
}

// see updates the moved flag when the live route diverges from the cached route and refreshes the edge schedule. Callers must hold c.mu.
func (c *Chat) see(live Witness) {
	if moved := Moved(c.clock.window(live)); moved != c.moved {
		c.moved = moved
		c.plan()
	}
}

// edged fires when a scheduled edge timestamp arrives and notifies Owner.Act if an action is due.
func (c *Chat) edged(ctx context.Context, t *ticket) {
	c.mu.Lock()
	if c.edge != t || c.dropped {
		c.mu.Unlock()
		return
	}
	c.edge = nil
	now := time.Now()
	if c.spent != nil && !c.spent.due.After(now) {
		c.tried = c.spent
	}
	if e := c.clock.event; e != nil && !e.Estimated.IsZero() && !e.Estimated.After(now) {
		c.triedCold = e.Estimated
	}
	session := c.session
	c.mu.Unlock()
	live := c.host.owner.Witness(session)
	c.mu.Lock()
	if c.dropped || c.session != session {
		c.plan()
		c.mu.Unlock()
		return
	}
	c.moved = Moved(c.clock.window(live))
	c.triedMoved = c.triedMoved || c.moved
	action := c.decide(false, now, nil, c.pace, live).Action
	c.mu.Unlock()
	if action != "" && ctx.Err() == nil {
		c.host.owner.Act(session, action)
	}
	c.mu.Lock()
	c.plan()
	c.mu.Unlock()
}
