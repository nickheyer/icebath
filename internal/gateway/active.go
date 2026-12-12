package gateway

import (
	"slices"
	"time"
)

// The idle and daily resets measure how long the people of a chat were away, so their clock moves only with what a person does: a
// message they send, the end of a reply to one, or the chat being opened. What icebath writes into the session on its own (a scheduled
// result, a finished background command, a message an integration injected) leaves the clock alone, or a chat that gets an hourly
// report would never reset however long nobody wrote in it.

// Advances the activity clock before requesting a turn from the session.
func (r *route) personSeen(now time.Time) {
	r.mu.Lock()
	r.Active = now
	r.mu.Unlock()
}

// Records an incoming human message timestamp and increments the pending human reply count.
func (r *route) personWrote(now time.Time) {
	r.mu.Lock()
	r.Active = now
	r.Awaiting++
	r.mu.Unlock()
}

// Claims one pending human message when a reply starts so completion advances the activity clock.
func (r *route) replyBegan() {
	r.mu.Lock()
	if !r.Theirs && r.Awaiting > 0 {
		r.Awaiting--
		r.Theirs, r.took = true, true
	} else {
		r.took = false
	}
	r.mu.Unlock()
}

// Releases any claimed human message count when a starting turn is unasked or non-human, reporting whether saved state changed.
func (r *route) replyUnasked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.Theirs && !r.took {
		return false
	}
	if r.took {
		r.Awaiting++
		r.took = false
	}
	r.Theirs = false
	return true
}

// Advances the activity clock after catch-up delivers a completed human reply while disconnected.
func (r *route) replyCaughtUp(now time.Time, over bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Active = now
	if over && !slices.ContainsFunc(r.Waiters, func(w waiter) bool { return w.Session == r.Session }) {
		r.Theirs, r.Awaiting, r.took = false, 0, false
	}
}

// Consumes one pending human message that steered into the running reply, which is that person's reply from now on, so the activity
// clock moves to now. It reports whether saved state changed.
func (r *route) replyJoined(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Awaiting > 0 {
		r.Awaiting--
		r.Theirs, r.Active = true, now
		return true
	}
	return false
}

// Advances the activity clock when a human turn finishes and reports whether the clock moved.
func (r *route) replyEnded(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.took = false
	if !r.Theirs {
		return false
	}
	r.Theirs, r.Active = false, now
	return true
}

// lastActive returns the time the resets count from: the person's last activity on the route, or stored, when the session last
// changed, for a route that recorded none (one found again by its chat after its saved link was forgotten), and never earlier than
// the chat was last opened.
func (r *route) lastActive(stored time.Time) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := stored
	if !r.Active.IsZero() {
		last = r.Active
	}
	if r.Opened.After(last) {
		last = r.Opened
	}
	return last
}
