package server

import (
	"context"

	"github.com/rs/zerolog/log"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/reach"
)

// A pick for the person's next reply alone that the reply running took up: its record, with what the session held before, and the
// fallback state the session had, set aside while the pick's model is the one it runs on, so a fallback taken in that reply is never the
// session's afterwards
type onceTaken struct {
	kept     reach.Kept
	failover *failover
}

// The pick for the person's next reply alone that the session keeps, false for none
func (a *Agent) onceOf(r *run) (reach.Kept, bool) {
	return reach.Read(a.ownSettings(r).GetString(agentconfig.ModelOnce))
}

// The reply starts: one a person started takes up the pick for their next reply alone, the session holding its model, provider and
// effort and its fallback state set aside until the reply ends; true then. A pick a reply took up that never ended, cut by a restart, is
// undone first
func (a *Agent) takeOnce(ctx context.Context, r *run, personal bool) bool {
	kept, ok := a.onceOf(r)
	if !ok {
		return false
	}
	if kept.Taken {
		a.undoOnce(ctx, r, kept, nil, false)
		return false
	}
	if !personal {
		return false
	}
	_, was, _ := a.routeBy(r, a.ownSettings(r), a.viewing(r))
	if err := a.restoreOwn(ctx, r, kept.Take(r.own(), agentconfig.ModelOnce)); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("The model picked for the next reply could not be taken up")
		return false
	}
	a.noteSwitch(r, was, true)
	taken, _ := a.onceOf(r)
	r.mu.Lock()
	r.once = &onceTaken{kept: taken, failover: r.failover}
	r.failover = nil
	r.mu.Unlock()
	return true
}

// The reply that took the pick up ended, however it ended: the session holds what it held before again, its fallback state as it was, a
// pick for a later reply made meanwhile waiting on; a reply that made no model call leaves the pick waiting for the next one
func (a *Agent) endOnce(ctx context.Context, r *run) {
	r.mu.Lock()
	taken := r.once
	r.once = nil
	unused := r.spent.calls == r.turnCalls
	r.mu.Unlock()
	if taken != nil {
		a.undoOnce(ctx, r, taken.kept, taken.failover, unused)
	}
}

// Puts the session back as it was before a reply took the pick up, the person told; with again the pick waits for the next reply once more
func (a *Agent) undoOnce(ctx context.Context, r *run, kept reach.Kept, stash *failover, again bool) {
	picked := a.modelWords(r)
	values := kept.Restore(agentconfig.ModelOnce)
	switch later, ok := a.onceOf(r); {
	case ok && !later.Taken:
		// A pick for a later reply made while this one ran waits on
		values[agentconfig.ModelOnce] = later.String()
	case again:
		values[agentconfig.ModelOnce] = reach.Kept{Values: kept.Values}.String()
	}
	_, was, _ := a.routeBy(r, a.ownSettings(r), a.viewing(r))
	if err := a.restoreOwn(context.WithoutCancel(ctx), r, values); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("The model of the session could not be put back after the reply picked for")
		return
	}
	r.mu.Lock()
	r.failover = stash
	r.mu.Unlock()
	if again {
		a.tell(r, "The reply ended before it asked "+picked+" anything, so your next message is answered by it alone.")
		return
	}
	a.noteSwitch(r, was, false)
	a.tell(r, "Model is back to "+a.modelWords(r)+" in this session, after one reply on "+picked+".")
}

// A session held again whose pick for one reply was taken up by a reply a restart cut: the session goes back to what it held before
func (a *Agent) uncut(ctx context.Context, r *run) {
	if kept, ok := a.onceOf(r); ok && kept.Taken {
		a.undoOnce(ctx, r, kept, nil, false)
	}
}
