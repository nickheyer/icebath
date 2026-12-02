package server

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What becomes of a run of a job an icebath left cut off, by the job's misfire rule, as alpha has it: as icebath stops, the run ends as
// stopped, as alpha marks a running job interrupted; found cut off by an icebath that ended, the job runs again from the start now when it
// is still on and catches up a run it misses, unless its next run is due within its grace, through its own path, so its script, its
// bookkeeping and its delivery are those of any run; else the cut run is told as such and the job runs at its next time
func (s *Scheduler) TakeUp(_ context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	fail := func(why string) runner.Taking { return runner.Taking{Way: runner.TakeFail, Why: why} }
	if cut.Stopping {
		return fail("")
	}
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return fail("Its job could not be read, so it was not run again. " + strs.Full(err.Error()))
	}
	job, err := Find(jobs, cut.Record.Origin)
	if err != nil {
		return fail("Its job is gone, so it was not run again.")
	}
	catchUp := cfg.GetBool(cronconfig.CatchUp)
	if job.CatchUp != nil {
		catchUp = *job.CatchUp
	}
	allowed := grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, zone(cfg)))
	switch {
	case !job.Runnable():
		return fail("Its job is paused or done, so it was not run again.")
	case !catchUp:
		return fail("Its job does not catch up a run it missed, so it runs again at its next time.")
	case !job.NextRunAt.IsZero() && time.Until(job.NextRunAt) <= allowed:
		return fail("Its job runs again at its next time, which is due within its grace.")
	case !s.start(cfg, job.ID, "", ""):
		return fail("Its job is running already, so it was not run again.")
	}
	return fail("Its job was run again from the start, as it catches up a run it missed.")
}
