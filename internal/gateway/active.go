package gateway

import (
	"slices"
	"time"
)

// The idle and daily resets measure how long the people of a chat were away, so their clock moves only with what a person does: a
// message they send, the end of a reply to one, or the chat being opened. What icebath writes into the session on its own (a scheduled
// result, a finished background command, a message an integration injected) leaves the clock alone, or a chat that gets an hourly
// report would never reset however long nobody wrote in it.

// personWrote records that a person's message reached the route at now and is owed a reply.
func (r *route) personWrote(now time.Time) {
	r.mu.Lock()
	r.Active, r.Awaited = now, true
	r.mu.Unlock()
}

// replyBegan settles, when a reply begins, whether it answers a person's message. A reply already under way when the chat follows
// it again, after a restart or when the chat app reconnected, keeps what was settled at its start.
func (r *route) replyBegan() {
	r.mu.Lock()
	r.took = r.Awaited
	r.Theirs, r.Awaited = r.Theirs || r.Awaited, false
	r.mu.Unlock()
}

// replyUnasked settles that the reply that begins answers nobody's message, as the agent tells of a scheduled result or a finished
// background command: its end moves no clock, and a person's message that was taken for its start still waits for its own reply. It
// reports whether that changed the saved route.
func (r *route) replyUnasked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.Theirs {
		return false
	}
	r.Theirs, r.Awaited, r.took = false, r.Awaited || r.took, false
	return true
}

// replyCaughtUp moves the clock to now for a reply to a person that reached the chat after it ended with nothing following the
// session, such as one written while the chat app was away. With over set, no reply to a person is under way in the session, so
// unless a message still waits for its reply, none is left to move the clock.
func (r *route) replyCaughtUp(now time.Time, over bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Active = now
	if over && !slices.ContainsFunc(r.Waiters, func(w waiter) bool { return w.Session == r.Session }) {
		r.Theirs, r.Awaited, r.took = false, false, false
	}
}

// replyJoined settles that a person's message which joined the running reply, instead of waiting for the next one, has its reply.
func (r *route) replyJoined() {
	r.mu.Lock()
	r.Theirs, r.Awaited = r.Theirs || r.Awaited, false
	r.mu.Unlock()
}

// replyEnded moves the clock to now when the reply that ended answered a person, and reports whether it moved.
func (r *route) replyEnded(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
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
