package relay

import (
	"context"
	"sync"
	"time"
)

// Live states of a Bot Session, reported to the bots that message it. They are read at answer time and never stored.
const (
	// The Bot Session has no reply running.
	Idle = "idle"
	// A reply is running in the Bot Session.
	Working = "working"
	// The running reply waits for the bot's own user to approve a command.
	WaitingApproval = "waiting_approval"
	// The running reply waits for the bot's own user to answer a question.
	WaitingClarify = "waiting_clarify"
	// icebath is not starting new replies for the profile, such as while it is paused or its folder moves.
	Paused = "paused"
)

// Prompt kinds a running reply waits on, as the strip of a sender's deliveries names them.
const (
	askApproval = "approval"
	askClarify  = "clarify"
)

// asks tracks the human prompts each session's running reply waits on, fed by human input hooks.
type asks struct {
	mu sync.Mutex
	// Open prompt kinds keyed by session, then by request ID
	open map[string]map[string]string
}

// Asked records that the reply running in session waits on a human prompt of kind ("approval", "clarify", "sudo", "secret", or
// "extension"). A password or secret the user must type reads as a question to answer.
func (r *Relay) Asked(session, id, kind string) {
	if session == "" || id == "" {
		return
	}
	switch kind {
	case "approval", "sudo":
		kind = askApproval
	case "clarify", "extension", "secret":
		kind = askClarify
	default:
		return
	}
	r.asks.mu.Lock()
	defer r.asks.mu.Unlock()
	if r.asks.open == nil {
		r.asks.open = map[string]map[string]string{}
	}
	if r.asks.open[session] == nil {
		r.asks.open[session] = map[string]string{}
	}
	r.asks.open[session][id] = kind
}

// Answered records that a human prompt in session resolved.
func (r *Relay) Answered(session, id string) {
	r.asks.mu.Lock()
	defer r.asks.mu.Unlock()
	if open := r.asks.open[session]; open != nil {
		delete(open, id)
		if len(open) == 0 {
			delete(r.asks.open, session)
		}
	}
}

// waiting returns the prompt kind the reply running in session waits on, approvals first, or empty when none is open.
func (r *Relay) waiting(session string) string {
	r.asks.mu.Lock()
	defer r.asks.mu.Unlock()
	kinds := r.asks.open[session]
	for _, kind := range []string{askApproval, askClarify} {
		for _, open := range kinds {
			if open == kind {
				return kind
			}
		}
	}
	return ""
}

// State returns the live state of the named profile's Bot Session.
func (r *Relay) State(ctx context.Context, name string) string {
	if r.paused(name) {
		return Paused
	}
	session, err := r.tip(ctx, name)
	if err != nil || session == "" {
		return Idle
	}
	if !r.busy(session) {
		return Idle
	}
	switch r.waiting(session) {
	case askApproval:
		return WaitingApproval
	case askClarify:
		return WaitingClarify
	}
	return Working
}

// Waits returns the prompt kind ("approval" or "clarify") the reply running in the named profile's Bot Session waits on, or empty.
func (r *Relay) Waits(ctx context.Context, name string) string {
	session, err := r.tip(ctx, name)
	if err != nil || session == "" || !r.busy(session) {
		return ""
	}
	return r.waiting(session)
}

// busy reports whether a reply is running or queued in session. An idle session waits on nothing, so any prompt still recorded for it
// was resolved without a hook and is forgotten.
func (r *Relay) busy(session string) bool {
	if _, ok := r.host.Driver(); ok && !r.host.Idle(session) {
		return true
	}
	r.asks.mu.Lock()
	delete(r.asks.open, session)
	r.asks.mu.Unlock()
	return false
}

// paused reports whether icebath is not starting new replies for the profile.
func (r *Relay) paused(name string) bool {
	if host := r.host.Context(); host != nil && host.Err() != nil {
		return true
	}
	return r.host.Held(name) != "" || r.holding(name, time.Now())
}

// tip returns the session where the named profile's Bot Session continues, or empty when it has none yet.
func (r *Relay) tip(ctx context.Context, name string) (string, error) {
	chat, err := r.Chat(ctx, name, false)
	if err != nil || chat == nil {
		return "", err
	}
	store, err := r.host.Store(r.config.In(name))
	if err != nil {
		return "", err
	}
	tip, err := store.Tip(ctx, chat.GetId())
	if err != nil || tip == "" {
		return chat.GetId(), nil
	}
	return tip, nil
}
