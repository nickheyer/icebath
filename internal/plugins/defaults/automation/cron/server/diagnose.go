package server

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Issue is a health problem of one job found by Diagnose.
type Issue struct {
	Job, Name string
	// Problem says what is wrong, Detail adds the evidence, and Fix what to do about it.
	Problem, Detail, Fix string
	// Severe marks a problem that stops the job from running or delivering. Others are warnings.
	Severe bool
	// Key identifies the problem for the job across checks.
	Key string
}

// Diagnose checks every job of cfg and returns the problems found, with the number of jobs checked.
func (s *Scheduler) Diagnose(cfg *config.Config) ([]Issue, int, error) {
	jobs, err := s.List(cfg)
	if err != nil {
		return nil, 0, err
	}
	var out []Issue
	for _, job := range jobs {
		out = append(out, s.problemsOf(cfg, job, time.Now())...)
	}
	return out, len(jobs), nil
}

// problemsOf returns the problems of one job.
func (s *Scheduler) problemsOf(cfg *config.Config, job *Job, now time.Time) []Issue {
	name := cmp.Or(job.Name, job.ID)
	issue := func(key, problem, detail, fix string, severe bool) Issue {
		return Issue{Job: job.ID, Name: name, Problem: problem, Detail: detail, Fix: fix, Severe: severe, Key: key + ":" + job.ID}
	}
	open := "Read its runs with /cron runs " + job.ID + "."
	var out []Issue
	active := job.Runnable()
	switch {
	case job.FailureStreak >= 3:
		out = append(out, issue("failing", name+" failed its last "+strs.Count(job.FailureStreak, "run"), strs.Line(job.LastError),
			open+" Resolve the reported error or pause the job.", true))
	case job.LastStatus == statusError:
		out = append(out, issue("failed", name+" failed its last run", strs.Line(job.LastError), open, false))
	case job.LastStatus == statusMissed:
		out = append(out, issue("missed", name+" missed its run", strs.Line(job.LastError),
			"Resume it with a new time, or run it now with /cron run "+job.ID+".", false))
	}
	if job.LastDeliveryError != "" {
		out = append(out, issue("undelivered", "Failed to deliver last result of "+name, strs.Line(job.LastDeliveryError),
			"Check the delivery destination for "+name+" in /cron, then run it again with /cron run "+job.ID+".", false))
	}
	if job.LastFireError != "" {
		out = append(out, issue("held", "The last due run of "+name+" was held at "+job.LastFireErrorAt.Local().Format(time.DateTime),
			job.LastFireError, "It runs at the next check that can start it. Run it now with /cron run "+job.ID+".", false))
	}
	// A run that started well past the instant it served was a catch-up. The note clears at the next on-time run.
	allowed := grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, zone(cfg)))
	if !job.Fired.IsZero() && !job.LastRunAt.Before(job.Fired) && job.LastRunAt.Sub(job.Fired) > allowed {
		out = append(out, issue("late", name+" last ran as a catch-up, "+strs.Span(job.LastRunAt.Sub(job.Fired).Round(time.Minute))+" late",
			"It was scheduled for "+job.Fired.Local().Format(time.DateTime)+".", "This clears at the next on-time run. Keep icebath "+
				"running so runs start on time.", false))
	}
	if active && job.NoAgent && job.Script == "" {
		out = append(out, issue("empty", name+" is agentless without a script", "",
			"Assign a script to "+name+" in /cron, or enable agent execution.", true))
	}
	if active && job.Script != "" {
		if _, err := s.host.Script(cfg, job.Script, job.Interpreter); err != nil {
			out = append(out, issue("script", "Script for "+name+" cannot run", strs.Full(err.Error()), strs.Full(err.Error()), true))
		}
	}
	if active && job.Workdir != "" {
		if _, err := os.Stat(fsx.ExpandHome(job.Workdir)); errors.Is(err, fs.ErrNotExist) {
			out = append(out, issue("workdir", "Working folder for "+name+" is missing", job.Workdir,
				"Choose an existing folder for "+name+" in /cron.", true))
		}
	}
	if job.Timezone != "" {
		if _, err := time.LoadLocation(job.Timezone); err != nil {
			out = append(out, issue("zone", "Invalid time zone for "+name+", so it uses the profile time zone", job.Timezone,
				"Set a valid time zone such as Europe/Paris for "+name+" in /cron.", false))
		}
	}
	switch {
	case active && job.NextRunAt.IsZero():
		out = append(out, issue("unscheduled", name+" is enabled without a next run time", "",
			"Check the schedule for "+name+" in /cron, or pause and resume it.", false))
	case active && now.Sub(job.NextRunAt) > OverdueSlack && s.Holding(cfg, job) == nil:
		out = append(out, issue("overdue", name+" is overdue by "+strs.Span(now.Sub(job.NextRunAt).Round(time.Minute)), "",
			"Scheduled jobs are not running for this profile. Run /cron status to see why, and keep icebath running.", false))
	}
	if !job.Queued.IsZero() && now.Sub(job.Queued) > OverdueSlack && !s.Running(cfg, job.ID) {
		out = append(out, issue("queued", "A run-now of "+name+" has waited since "+job.Queued.Local().Format(time.DateTime), "",
			"It starts at the next check of an icebath scheduling this profile. Run /cron status to see whether one is.", false))
	}
	return out
}
