package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TakeUp decides what happens to an interrupted loop or heartbeat wakeup. A wakeup cut before its turn began (its run still waited, or
// it never passed its admission check) goes back to its schedule, so it fires again when due without counting as a run. A wakeup cut
// mid-turn resumes when its loop or heartbeat is still active and still waiting for that wakeup.
func (l *Loops) TakeUp(ctx context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	session, kind := cut.Record.Origin, cut.Record.Source
	sets, err := l.storeOf(cfg).Load()
	if err != nil {
		return runner.Taking{Way: runner.TakeFail, Why: "Could not read loop state to resume the wakeup. " + strs.Full(err.Error())}
	}
	// A run left at shutdown still carries its claim. A run recovered after a crash does not, and then the claim in flight is the one
	// stored, because a session runs at most one wakeup of each kind at a time and its claim stays until this recovery settles it.
	claim := claimOf(cut.Request.RequestID)
	set := sets[session]
	if claim == "" && set != nil {
		switch {
		case kind == KindLoop && set.Loop != nil && set.Loop.Awaiting:
			claim = set.Loop.Claim
		case kind == KindHeartbeat && set.Heartbeat != nil && set.Heartbeat.Awaiting:
			claim = set.Heartbeat.Claim
		}
	}
	w := wake{session: session, kind: kind, claim: claim}
	in := flightOf(set, kind, claim)
	switch {
	case !in.claimed:
		return runner.Taking{Way: runner.TakeFail, Why: "The " + kind + " is no longer waiting for this wakeup."}
	case cut.Record.State == runner.Waiting || !*in.started:
		l.refund(ctx, cfg, w)
		return runner.Taking{Way: runner.TakeFail, Why: "The wakeup had not started when icebath stopped, so it went back to its schedule."}
	case in.status != active:
		return runner.Taking{Way: runner.TakeFail, Why: "The " + kind + " was paused or ended, so its wakeup does not resume."}
	}
	profile := cfg.Profile()
	request := cut.Resumed()
	// The resumed attempt sends a new message, so it needs its own admission request ID.
	request.RequestID = claimRequest(kind, claim, max(cut.Record.Attempt, 1)+1)
	return runner.Taking{Way: runner.TakeResume, Request: request, Ended: func(run *runner.Run) {
		// Mark as settling so completion handling runs once the resumed wakeup finishes.
		l.settling(profile, session, true)
		l.ended(cfg, w, run)
	}}
}
