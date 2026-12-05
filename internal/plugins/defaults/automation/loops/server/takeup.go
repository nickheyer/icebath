package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What becomes of a wakeup an icebath left cut off, as icebath stops or as one that ended is found: while the loop or the heartbeat it
// was started for still waits for it, its session goes on from where it was, told it was cut off, and what comes of it is taken as of any
// wakeup, a loop's reply judged against its end. One whose loop or heartbeat is gone, paused or stopped, or waits for no wakeup any more,
// is told as cut off
func (l *Loops) TakeUp(_ context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	session, kind := cut.Record.Origin, cut.Record.Source
	sets, err := l.storeOf(cfg).Load()
	if err != nil {
		return runner.Taking{Way: runner.TakeFail, Why: "Its loop could not be read, so the wakeup was not taken up again. " + strs.Full(err.Error())}
	}
	set := sets[session]
	waits := set != nil && (kind == KindLoop && set.Loop != nil && set.Loop.Status == active && set.Loop.Awaiting ||
		kind == KindHeartbeat && set.Heartbeat != nil && set.Heartbeat.Status == active && set.Heartbeat.Awaiting)
	if !waits {
		return runner.Taking{Way: runner.TakeFail, Why: "Its loop no longer waits for the wakeup, so the wakeup was not taken up again."}
	}
	profile := cfg.Profile()
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed(), Ended: func(run *runner.Run) {
		// The wakeup counts as one whose loop is yet to be told from here on, as one started here does from its start
		l.settling(profile, session, true)
		l.ended(cfg, wake{session: session, kind: kind}, run)
	}}
}
