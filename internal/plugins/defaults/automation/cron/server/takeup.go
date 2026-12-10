package server

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// TakeUp handles interrupted job runs found during recovery: skips on shutdown, or restarts eligible catch-up runs when the next run is outside grace.
func (s *Scheduler) TakeUp(_ context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	fail := func(why string) runner.Taking { return runner.Taking{Way: runner.TakeFail, Why: why} }
	if cut.Stopping {
		return fail("")
	}
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return fail("Could not read job configuration, so the run was not restarted. " + strs.Full(err.Error()))
	}
	job, err := Find(jobs, cut.Record.Origin)
	if err != nil {
		return fail("Job no longer exists, so the run was not restarted.")
	}
	catchUp := cfg.GetBool(cronconfig.CatchUp)
	if job.CatchUp != nil {
		catchUp = *job.CatchUp
	}
	allowed := grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, zone(cfg)))
	switch {
	case !job.Runnable():
		return fail("Job is paused or completed, so the run was not restarted.")
	case !catchUp:
		return fail("Job does not catch up missed runs; it will run at its next scheduled time.")
	case !job.NextRunAt.IsZero() && time.Until(job.NextRunAt) <= allowed:
		return fail("Next scheduled run is within the grace period, so the run was not restarted.")
	case !s.start(cfg, job.ID, "", ""):
		return fail("Job is already running, so the run was not restarted.")
	}
	return fail("Restarted job from the beginning to catch up on the missed run.")
}
