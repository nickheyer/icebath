package server

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// busyMode returns how input arriving while r replies is handled: a chat app message follows the chat mode unless /busy set the
// input mode for the session, and any other input follows the input mode. Requires r.mu.
func (a *Agent) busyMode(r *run, chat bool) string {
	busied := a.config.In(r.profile).With(r.overrides.Layer())
	own := false
	if r.overrides != nil {
		_, own = r.overrides.Values[agentconfig.BusyInputMode]
	}
	if chat && !own {
		return busied.GetString(agentconfig.BusyChatMode)
	}
	return busied.GetString(agentconfig.BusyInputMode)
}

// Preempt lets a chat message whose text is not ready yet, such as a voice note still being transcribed, interrupt the session's
// running reply now when the busy rules would let it interrupt: the interrupt busy mode, past the follow-up grace window, not a
// waiting message. It admits nothing: the message arrives through Send once its text is ready and runs as the next reply, while the
// stopped reply keeps its queued and steering inputs. Where it stops the reply it tells the chat so, as Send does for an interrupt.
func (c Chats) Preempt(_ context.Context, session string, said gateway.Said) error {
	if said.Waits {
		return nil
	}
	a := c.Agent
	r := a.here(session)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.busy || a.busyMode(r, true) != agentconfig.BusyInterrupt || said.Grace > 0 && time.Since(r.began) <= said.Grace {
		return nil
	}
	r.yield.Store(true)
	// The chat hears at once that the reply stops for the note, as an interrupting message is told, instead of after the transcription.
	// The gateway spaces its acknowledgements, so the note's own Send never posts a second one right after this.
	if r.halts(hooks.StopInterrupted) {
		a.noteTaken(r, agentv1.NoticeKind_NOTICE_KIND_STOPPING, "")
	}
	return nil
}
