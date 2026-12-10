package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// TakeUp decides whether to resume an interrupted loop or heartbeat wakeup.
// It resumes the run if the target loop or heartbeat is still active and awaiting completion.
func (l *Loops) TakeUp(_ context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	session, kind := cut.Record.Origin, cut.Record.Source
	sets, err := l.storeOf(cfg).Load()
	if err != nil {
		return runner.Taking{Way: runner.TakeFail, Why: "Could not read loop state to resume the wakeup. " + strs.Full(err.Error())}
	}
	set := sets[session]
	waits := set != nil && (kind == KindLoop && set.Loop != nil && set.Loop.Status == active && set.Loop.Awaiting ||
		kind == KindHeartbeat && set.Heartbeat != nil && set.Heartbeat.Status == active && set.Heartbeat.Awaiting)
	if !waits {
		return runner.Taking{Way: runner.TakeFail, Why: "The loop is no longer waiting for this wakeup."}
	}
	profile := cfg.Profile()
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed(), Ended: func(run *runner.Run) {
		// Mark as settling so completion handling runs once the resumed wakeup finishes.
		l.settling(profile, session, true)
		l.ended(cfg, wake{session: session, kind: kind}, run)
	}}
}
