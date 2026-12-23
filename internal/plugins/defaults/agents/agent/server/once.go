package server

import (
	"context"

	"github.com/rs/zerolog/log"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/reach"
)

// onceTaken saves the session's prior route and failover state while a one-reply model override is active.
type onceTaken struct {
	kept     reach.Kept
	failover *failover
}

// onceOf returns the pending or active one-reply model override for r.
func (a *Agent) onceOf(r *run) (reach.Kept, bool) {
	return reach.Read(a.ownSettings(r).GetString(agentconfig.ModelOnce))
}

// takeOnce applies a pending one-reply override for a user turn, returning true if applied.
// Leftover taken overrides from an interrupted turn are reverted first.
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
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to apply one-reply model override")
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

// endOnce reverts the active one-reply override when the turn ends, keeping it for the next message if no model calls were made.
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

// undoOnce restores the session's prior model settings and failover state, re-arming the override if again is true.
func (a *Agent) undoOnce(ctx context.Context, r *run, kept reach.Kept, stash *failover, again bool) {
	picked := a.modelWords(r)
	values := kept.Restore(agentconfig.ModelOnce)
	switch later, ok := a.onceOf(r); {
	case ok && !later.Taken:
		// Preserve a newer override queued while this turn ran.
		values[agentconfig.ModelOnce] = later.String()
	case again:
		values[agentconfig.ModelOnce] = reach.Kept{Values: kept.Values}.String()
	}
	_, was, _ := a.routeBy(r, a.ownSettings(r), a.viewing(r))
	if err := a.restoreOwn(context.WithoutCancel(ctx), r, values); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to restore session model after one-reply override")
		return
	}
	r.mu.Lock()
	r.failover = stash
	r.mu.Unlock()
	if again {
		a.tell(r, "The reply ended before it used "+picked+", so "+picked+" answers your next message instead.")
		return
	}
	a.noteSwitch(r, was, false)
	a.tell(r, "Model is back to "+a.modelWords(r)+" in this session, after one reply on "+picked+".")
}

// uncut reverts any active one-reply override left behind after a process restart.
func (a *Agent) uncut(ctx context.Context, r *run) {
	if kept, ok := a.onceOf(r); ok && kept.Taken {
		a.undoOnce(ctx, r, kept, nil, false)
	}
}
