package server

import (
	"os"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// ownerGone reports whether the local process that created claim c has exited.
// Returns false for claims created on other hosts.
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

// resume restores a paused job to scheduled state, preserving any overdue recurring run for misfire handling or computing the next run time.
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
