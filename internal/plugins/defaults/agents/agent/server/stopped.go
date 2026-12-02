package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/hooks"
)

// Stops the reply running in the session for the cause given, which agent_loop_stopped tells the hooks: the first cause a reply is stopped
// for is the one it names. False while the session started no reply to stop; r.mu held
func (r *run) halts(cause string) bool {
	if r.stop == nil {
		return false
	}
	if r.halt == "" {
		r.halt = cause
	}
	r.stop()
	return true
}

// Tells the hooks of agent_loop_stopped that a reply of the session was stopped from outside before it ended, once for the reply, in the
// background so no hook holds up what the person sent meanwhile: the turn the stop ended, empty for a reply stopped before its turn
// began, and why, icebath stopping or what started the reply cancelling it where nothing that stopped it named a cause
func (a *Agent) loopStopped(r *run, severed hooks.Turn, cause string) {
	settings := a.ownSettings(r)
	if !a.hooks.Has(settings, hooks.AgentLoopStopped) {
		return
	}
	switch {
	case cause != "":
	case a.ctx.Err() != nil:
		cause = hooks.StopShutdown
	default:
		cause = hooks.StopCancelled
	}
	id := r.sessionID()
	ctx := context.WithoutCancel(a.ctx)
	platform := severed.Platform
	if platform == "" {
		if session, _, err := a.stored(ctx, id); err == nil {
			platform = platformOf(session)
		}
	}
	// A session a chat of a chat app talks to is named by the key of that chat, as the hooks of its messages name it
	key := id
	if a.chats != nil && a.chats.Host() != nil {
		if chat, ok := a.chats.Host().KeyOf(settings.Profile(), id); ok {
			key = chat
		}
	}
	event := hooks.LoopStopped{SessionKey: key, Session: id, Platform: platform, Turn: severed.ID, Task: severed.Task,
		Reason: hooks.StopReason(cause), Invalidation: cause}
	fire := func() { a.hooks.Fire(ctx, settings, event) }
	// Once the agent is closing nothing new starts in the background, so the hooks hear of it here, where Close waits
	if !a.aside(fire) {
		fire()
	}
}
