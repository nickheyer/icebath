package server

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Stalled reports how long the reply running in session has made no progress while it ran no model request or tool call and waited
// on nobody, what it last did, and whether a reply is running there at all. The gateway tells a chat whose message waits behind a
// reply that stopped moving, once per stall (gateway.Lively). The agent's own progress record is the one clock: a running model
// request or tool call, a summary being written, and a reply waiting on a person are never idle.
func (c Chats) Stalled(_ context.Context, session string) (time.Duration, string, bool) {
	a := c.Agent
	r := a.here(session)
	if r == nil {
		return 0, "", false
	}
	r.mu.Lock()
	busy, doing := r.busy, r.doing
	waiting := r.waitsOnUser() || r.cx.status != ""
	r.mu.Unlock()
	if !busy {
		return 0, "", false
	}
	if waiting || a.approvals != nil && len(a.approvals.Pending(r.sessionID())) > 0 {
		return 0, doing, true
	}
	r.progress.mu.Lock()
	defer r.progress.mu.Unlock()
	if r.progress.running > 0 {
		return 0, doing, true
	}
	return r.progress.stillFor(time.Now()), doing, true
}

// stillFor returns how long the turn has made no progress at now. While the liveness watchdog runs it is the idle time the watchdog
// counted, which leaves out time the computer slept, plus what passed since its last look when nothing moved meanwhile. Otherwise it
// is the time since the last progress. Requires p.mu.
func (p *progress) stillFor(now time.Time) time.Duration {
	if p.counted && p.countedMoves == p.moves {
		return p.idle + max(now.Sub(p.countedAt), 0)
	}
	return max(now.Sub(p.at), 0)
}

// count records the idle time the watchdog counted at now for the progress counter moves. Requires p.mu.
func (p *progress) count(idle time.Duration, moves uint64, now time.Time) {
	p.counted, p.idle, p.countedMoves, p.countedAt = true, idle, moves, now
}

// uncount drops the watchdog's idle count when the watchdog stops. Requires p.mu.
func (p *progress) uncount() {
	p.counted, p.idle = false, 0
}

// Unasked ends the pending question set of session because no chat could be shown it (gateway.Unasker), so the reply goes on
// without an answer at once instead of waiting out the clarify limit for an answer nobody was asked for.
func (c Chats) Unasked(ctx context.Context, session, set string, refused bool) error {
	return c.Agent.Undelivered(ctx, session, set, refused)
}

// Undelivered ends the active question set with tools.Undelivered, keeping the answers already recorded, because the client that was
// to show it could not. The notice tells the model why, so it goes on without the answer or asks another way. A chat app that refused
// the chat for good must not be asked again there.
func (a *Agent) Undelivered(ctx context.Context, id, set string, refused bool) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.questions == nil || r.questions.GetId() != set {
		return errQuestionsGone
	}
	if r.picked != nil {
		a.pickedAnswer(ctx, r, nil)
		return nil
	}
	r.undelivered = "The question could not be delivered to the chat, so nobody saw it."
	if refused {
		r.undelivered = "The question could not be delivered: the chat app refused it, so nobody saw it and it must not be sent there " +
			"another way."
	}
	r.settled <- tools.Undelivered
	r.unask()
	return nil
}
