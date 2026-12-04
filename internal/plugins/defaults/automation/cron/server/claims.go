package server

import (
	"os"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Whether the process that made the claim ran on this computer and ended, so its claim no longer holds the fire, as alpha's dead owner
// check. false for one of another computer, whose end can't be seen from here
func ownerGone(c *FireClaim) bool {
	if c == nil {
		return false
	}
	host, pid, ok := clocks.Owner(c.By)
	if !ok {
		return false
	}
	here, err := os.Hostname()
	return err == nil && host == here && pid != os.Getpid() && proc.Gone(pid)
}

// Resumes a paused job at the moment given, by alpha's rule: on, scheduled, its pause, its time to resume and what it set apart forgotten;
// a run of a recurring job that came while it was paused kept due, for the misfire rule to fire late or skip, otherwise its schedule's next
func resume(job *Job, now time.Time, loc *time.Location) error {
	if !pausing.Keeps(job.Schedule.Recurring(), job.NextRunAt, now) {
		next, err := NextRun(job.Schedule, time.Time{}, now, jobZone(job, loc), job.Repeat.Completed)
		if err != nil {
			return err
		}
		job.NextRunAt = next
	}
	job.Enabled, job.State, job.PausedAt, job.PausedReason, job.ResumeAt = true, Scheduled, time.Time{}, "", time.Time{}
	job.unpark()
	return nil
}
