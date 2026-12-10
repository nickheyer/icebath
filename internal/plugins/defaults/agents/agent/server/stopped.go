package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a reply stopped during its model request ends with when the text that streamed of it had turned into a loop of repeated text
const repetitionInterrupted = "The reply was stopped while it repeated the same text over and over, so none of it was kept."

// keepPartial keeps what streamed of a reply whose model request a stop cut short, so the next turn has a record of the half-finished
// reply, and gives the text the stopped reply ends with. What streamed is kept as an interrupted reply, its secrets masked. Text that had
// turned into a loop of repeated text is kept as the hidden interrupted reply alone, since a loop the model reads again starts it looping
// again, and so is a request that streamed nothing yet, the time it waited given as the reply. What the hold kept back was never shown and
// is not kept, and a late piece of the stopped attempt is fenced out. Nothing is kept while the turn was not stopped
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
	log.Info().Str("session", r.sessionID()).Int("partial", len(partial)).Msgf("Interrupted during the model request, %.1fs into it",
		elapsed.Seconds())
	if err := a.append(store, r, reply); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not keep what streamed of the reply a stop cut short")
	}
	return final
}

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
// background so no hook holds up what the user sent meanwhile: the turn the stop ended, empty for a reply stopped before its turn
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
