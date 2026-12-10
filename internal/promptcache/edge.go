package promptcache

import (
	"cmp"
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

const (
	// CompactShare is the least share of the compaction threshold a chat's context holds for the cache edge to compact it
	CompactShare = 0.5
	// Trigger is the trigger a compaction at the cache edge is reported under
	Trigger = "cache_expiry"
	// Budget is how many idle keep-alives one user message gets
	Budget = 3
)

// The edge actions Claim returns and the owner runs
const (
	Compact = "compact"
	Offload = "offload"
)

const due = "due"

// Edge is what the cache edge calls for now: Action is Compact, Offload or empty, and Compact and Offload say why each step is or is not
// due, "due" when it is
type Edge struct {
	Action, Compact, Offload string
}

// Pace is who paces a session: a subagent, a side agent, a session whose parent keeps its prefix warm, a run of one task nobody comes back
// to, and the session's source
type Pace struct {
	Delegate, Side, Skip, Finite bool
	Source                       string
}

// Human reports a chat a person types into
func (p Pace) Human() bool {
	if p.Delegate || p.Side || p.Skip || p.Finite {
		return false
	}
	// The cache duration's automatic pick is the shorter one exactly for a source that runs at a machine's pace
	return (*transport.Registry)(nil).CacheTime(nil, &provider.Request{Source: p.Source}, provider.Route{}) == transportconfig.CacheLong
}

// Size is what the cache edge reads of a session's context, filled by the owner from its compression engine
type Size struct {
	// Enabled reports compression on, and Holder a runtime that keeps the context itself
	Enabled, Holder bool
	// Threshold is the prompt size compression starts at, and Context the provider's count of the newest request
	Threshold, Context int
	// Rough is the rough size of the session now, Baseline the rough size its last compaction left, 0 when it never compacted, and Floor
	// the growth past it a session needs before it is compacted again
	Rough, Baseline, Floor int
	// Blocked is why the compressor holds compaction off now, empty when it does not
	Blocked string
}

// spent is a budget of keep-alives that ended: the moment the next keep-alive would have gone out, which the compaction edge decides at,
// the entry's lifetime and the prompt it was for
type spent struct {
	due     time.Time
	life    time.Duration
	witness Witness
}

// Decision returns what the cache edge calls for now, without claiming it. releasing is the owner releasing the chat, which ends a live
// budget now
func (c *Chat) Decision(releasing bool, now time.Time, size Size, pace Pace) Edge {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pace = pace
	return c.decide(releasing, now, &size, pace, live)
}

// Claim decides the cache edge and latches it in one step: Compact takes the ended budget, so the stretch compacts once, and at a release
// ends the live keep-alives first; Offload marks the stretch offloaded. The owner runs the action returned; nothing is sent after either
// until the next user message
func (c *Chat) Claim(releasing bool, now time.Time, size Size, pace Pace) string {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pace = pace
	action := c.decide(releasing, now, &size, pace, live).Action
	switch action {
	case Compact:
		if releasing {
			c.stop("owner releasing the agent: compacting first", true)
		}
		c.spent, c.compacted = nil, true
	case Offload:
		c.offloaded = true
	}
	c.plan()
	return action
}

// IsCold reports whether a rewrite of the chat's history breaks no cache: its route changed, or its proven or declared window is past
// its end and no keep-alive awaits its reply
func IsCold(c *Chat, now time.Time) bool {
	window, inFlight := c.Snapshot()
	return coldAt(window, inFlight, now)
}

// decide returns the edge decision. A nil size leaves out what only the owner knows: the context's size and the compressor's state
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

// compaction returns why the compaction edge is not due now, "due" when it is: the chat's budget of keep-alives ended, at a release a
// live one ends now, on a proven or declared window of any tier whose prompt did not change, the chat is a person's, its context is at
// least CompactShare of the threshold and grew since its last compaction, and nothing compacted it this stretch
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

// sessionGate returns why the chat is never compacted at the cache edge, empty when it may be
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

// windowGate returns why the ended budget's window does not compact now, empty when it does. Warmth is not checked: the summary is a fresh
// request, so a decision just past the entry's end still compacts before the next message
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

// offload returns why the offload edge is not due now, "due" when it is: the chat is idle and its cache is certainly over, once per
// stretch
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

// plan keeps one edge entry queued at the earliest moment a gate opens that no entry offered yet: the compaction moment of an ended
// budget, and the end of a proven or declared window while no keep-alive is armed. Callers hold the chat's lock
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
	// A route that left the cached prefix makes the cache cold at once, so the offload is offered now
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

// see notes whether the session's live route left the route of the clock's newest reply, which makes its cache cold at once, and plans the
// edge when that changed. Callers hold the chat's lock
func (c *Chat) see(live Witness) {
	if moved := Moved(c.clock.window(live)); moved != c.moved {
		c.moved = moved
		c.plan()
	}
}

// edged runs when an edge gate opens: when the gates the host can read pass, it tells the owner, which claims the edge with the size of
// the session's context and runs the action the claim returns. A moment once offered is not offered again until the turn ends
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
