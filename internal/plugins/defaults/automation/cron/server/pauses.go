package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// ParseUntil parses a relative duration (3h, 2d), clock time (9am, 17:30, tomorrow 9am), or future timestamp.
func ParseUntil(text string, now time.Time) (time.Time, error) {
	t := strings.TrimSpace(strings.ToLower(text))
	for _, word := range []string{"until ", "at ", "in "} {
		t = strings.TrimSpace(strings.TrimPrefix(t, word))
	}
	if t == "" {
		return time.Time{}, errors.New("Specify a resume time, such as 3h, 9am, or 2026-12-02T09:00.")
	}
	if length, ok := runner.Interval(t); ok && length > 0 {
		return now.Add(length), nil
	}
	day := now
	if rest, ok := strings.CutPrefix(t, "tomorrow"); ok {
		day, t = now.AddDate(0, 0, 1), strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), "at "))
		if t == "" {
			t = "00:00"
		}
	}
	if hour, minute, ok := parseClock(t); ok {
		at := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, now.Location())
		if !at.After(now) && day.Equal(now) {
			at = at.AddDate(0, 0, 1)
		}
		return at, nil
	}
	at, err := parseTime(strings.TrimSpace(text), now.Location())
	if err != nil {
		return time.Time{}, fmt.Errorf("Invalid resume time %q. Use a duration (3h, 2d), time of day (9am), or timestamp (2026-12-02T09:00).", strings.TrimSpace(text))
	}
	if !at.After(now) {
		return time.Time{}, errors.New("Resume time must be in the future, such as 3h or 2026-12-02T09:00.")
	}
	return at, nil
}

// PauseUntil pauses the job matching ref with an optional reason and automatic resume time, preserving NextRunAt for catch-up rules.
func (s *Scheduler) PauseUntil(ctx context.Context, cfg *config.Config, ref, why string, until time.Time) (*Job, error) {
	if !until.IsZero() && !until.After(time.Now()) {
		return nil, errors.New("Resume time must be in the future, such as 3h or 2026-12-02T09:00.")
	}
	return s.change(ctx, cfg, ref, func(job *Job) error { return pause(job, why, until, time.Now()) })
}

// pause marks job as paused until until (zero for indefinite) and clears parked retry/hold overrides. A job paused again keeps the time
// it was first paused, so pausing a paused job the same way leaves it as it was.
func pause(job *Job, why string, until, now time.Time) error {
	if job.State == Completed {
		return errors.New("Job has completed all scheduled runs. Update its schedule to run it again.")
	}
	if job.State != Paused || job.PausedAt.IsZero() {
		job.PausedAt = now
	}
	job.Enabled, job.State = false, Paused
	job.PausedReason, job.ResumeAt = why, until
	job.unpark()
	return nil
}

// ResumeAt schedules resumption at at, re-arms a completed one-time job, or resumes a paused job immediately when at is zero.
func (s *Scheduler) ResumeAt(ctx context.Context, cfg *config.Config, ref string, at time.Time) (*Job, error) {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	found, err := Find(jobs, ref)
	if err != nil {
		return nil, err
	}
	switch {
	case found.State == Completed && found.Schedule.Kind == KindOnce:
		return s.rearm(ctx, cfg, found.ID, at)
	case found.State == Completed:
		return nil, errors.New("Job has completed all scheduled runs. Update its schedule to run it again.")
	case found.Runnable():
		return nil, errors.New("Job is not paused. Pause it until a target time to schedule resumption.")
	case !at.IsZero() && at.After(time.Now()):
		return s.change(ctx, cfg, found.ID, func(job *Job) error {
			job.ResumeAt = at
			return nil
		})
	}
	return s.Resume(ctx, cfg, found.ID)
}

// rearm resets a completed one-time job to run again at at (or now if at is zero or past).
func (s *Scheduler) rearm(ctx context.Context, cfg *config.Config, id string, at time.Time) (*Job, error) {
	now := time.Now()
	if at.IsZero() || at.Before(now) {
		at = now
	}
	store := storeOf(cfg)
	job, err := s.change(ctx, cfg, id, func(job *Job) error {
		if store.held(job, now) {
			return errors.New("Job is currently firing or running. Try again after it finishes.")
		}
		job.Schedule = Schedule{Kind: KindOnce, RunAt: at, Display: "once at " + at.Format("2006-01-02 15:04"), Hash: job.ID}
		job.Repeat.Completed, job.Enabled, job.State, job.NextRunAt = 0, true, Scheduled, at
		job.PausedAt, job.PausedReason, job.ResumeAt = time.Time{}, "", time.Time{}
		job.unpark()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return job, s.register(ctx, cfg, job)
}

// resumeDue unpauses paused jobs with an elapsed ResumeAt timestamp and returns copies of the resumed jobs.
func resumeDue(jobs []*Job, now time.Time, loc *time.Location, setting time.Duration) []*Job {
	var resumed []*Job
	for _, job := range jobs {
		if job.State != Paused || !pausing.Due(job.ResumeAt, now) {
			continue
		}
		if err := resume(job, now, loc, setting); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("Failed to resume paused job at scheduled time")
			continue
		}
		resumed = append(resumed, job.clone())
	}
	return resumed
}
