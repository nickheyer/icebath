package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// repetitionInterrupted replaces partial output when a stopped request had entered a repetition loop.
const repetitionInterrupted = "The reply was stopped because it repeated the same text, so the partial output was discarded."

// keepPartial saves streamed partial text for a stopped model request so the next turn sees it, and returns the final interrupted text.
// Streamed text is saved with secrets masked. Repetition loops and empty requests fall back to placeholder messages.
// Held-back text and superseded stream attempts are excluded, and nothing is saved if the turn was not stopped.
func (a *Agent) keepPartial(ctx context.Context, store sessions.Store, r *run, settings *config.Config, started time.Time) string {
	if ctx.Err() == nil {
		return ""
	}
	elapsed := time.Since(started)
	r.writer.Add(1)
	r.hold.reset()
	r.mu.Lock()
	partial := strings.TrimFunc(transport.StripReasoning(r.text.String()), strs.Space)
	r.mu.Unlock()
	var reply *sessionsv1.Message
	final := ""
	switch {
	case partial != "" && transport.Runaway(partial):
		reply, final = contexts.Interrupt(), repetitionInterrupted
	case partial != "":
		reply = &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, partial),
			FinishReason: sessions.StatusInterrupted}
		final = reply.GetText()
	default:
		reply, final = contexts.Interrupt(), fmt.Sprintf("Operation interrupted: waiting for model response (%.1fs elapsed).", elapsed.Seconds())
	}
	if th := turningOf(ctx); th != nil {
		th.finish = sessions.StatusInterrupted
	}
	log.Info().Str("session", r.sessionID()).Int("partial", len(partial)).Msgf("Interrupted during model request after %.1fs",
		elapsed.Seconds())
	if err := a.append(store, r, reply); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to save partial reply after interruption")
	}
	return final
}

// stop records an external cancellation cause for the active reply (first cause wins) and returns false if no reply started (caller holds r.mu).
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

// notifyStopped fires agent_loop_stopped hooks asynchronously once per externally stopped reply, defaulting to icebath shutdown or caller cancellation.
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
	// Derive the chat session key for platform-bound sessions so hooks receive the same identifier used by message hooks.
	key := id
	if a.chats != nil && a.chats.Host() != nil {
		if chat, ok := a.chats.Host().KeyOf(settings.Profile(), id); ok {
			key = chat
		}
	}
	event := hooks.LoopStopped{SessionKey: key, Session: id, Platform: platform, Turn: severed.ID, Task: severed.Task,
		Reason: hooks.StopReason(cause), Invalidation: cause}
	fire := func() { a.hooks.Fire(ctx, settings, event) }
	// Wait groups track background hook calls until Close finishes. Skip launching new hooks once closing.
	if !a.aside(fire) {
		fire()
	}
}
