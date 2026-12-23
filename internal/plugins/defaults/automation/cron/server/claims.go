package server

import (
	"os"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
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
// setting is the jobs late-start window, so a one-time job counts as past due by the same grace the due check applies.
func resume(job *Job, now time.Time, loc *time.Location, setting time.Duration) error {
	if !pausing.Keeps(job.Schedule.Recurring(), job.NextRunAt, now) {
		next, err := NextRun(job.Schedule, time.Time{}, now, jobZone(job, loc), job.Repeat.Completed)
		if err != nil {
			return err
		}
		job.NextRunAt = next
	}
	// A one-time job whose time passed while it was paused runs now instead of being retired as missed at the next check.
	if job.Schedule.Kind == KindOnce && !job.NextRunAt.IsZero() && now.Sub(job.NextRunAt) > grace(job, setting, jobZone(job, loc)) {
		job.Schedule = Schedule{Kind: KindOnce, RunAt: now, Display: "once at " + now.Format("2006-01-02 15:04"), Hash: job.ID}
		job.NextRunAt = now
	}
	job.Enabled, job.State, job.PausedAt, job.PausedReason, job.ResumeAt = true, Scheduled, time.Time{}, "", time.Time{}
	job.unpark()
	return nil
}
