package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The moment a user means by a time to resume: a length from now such as 3h, 2d or in 45m. A time of day such as 9am or 17:30, at its
// next coming, tomorrow before it naming the day after. Or a date and time such as 2026-12-02T09:00, read in the zone of now when it names
// none. Refused in words for a time that is past or can't be read
func ParseUntil(text string, now time.Time) (time.Time, error) {
	t := strings.TrimSpace(strings.ToLower(text))
	for _, word := range []string{"until ", "at ", "in "} {
		t = strings.TrimSpace(strings.TrimPrefix(t, word))
	}
	if t == "" {
		return time.Time{}, errors.New("Give a time to resume at, such as 3h, 9am or 2026-12-02T09:00.")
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
		return time.Time{}, fmt.Errorf("icebath can't read %q as a time to resume. Write a length such as 3h or 2d, a time of day such as "+
			"9am, or a date and time such as 2026-12-02T09:00.", strings.TrimSpace(text))
	}
	if !at.After(now) {
		return time.Time{}, errors.New("That time is in the past. Give a future time, such as 3h or 2026-12-02T09:00.")
	}
	return at, nil
}

// PauseUntil pauses the job with a reason until the given time, when it resumes automatically. A zero time pauses it with no end. Its
// next run is saved, matching alpha's pause, so after a resume, a run that came due in the meantime follows its misfire rule
func (s *Scheduler) PauseUntil(ctx context.Context, cfg *config.Config, ref, why string, until time.Time) (*Job, error) {
	if !until.IsZero() && !until.After(time.Now()) {
		return nil, errors.New("That time is in the past. Give a future time, such as 3h or 2026-12-02T09:00.")
	}
	return s.change(ctx, cfg, ref, func(job *Job) error { return pause(job, why, until, time.Now()) })
}

// Pauses the job in place at the moment given, saying why, until the time given, zero for a pause with no end: its next run is kept, and
// what was set apart from its schedule dropped. Refused for a job that ran all its runs
func pause(job *Job, why string, until, now time.Time) error {
	if job.State == Completed {
		return errors.New("That job has run all its runs. Change its schedule to run it again.")
	}
	job.Enabled, job.State = false, Paused
	job.PausedAt, job.PausedReason, job.ResumeAt = now, why, until
	job.unpark()
	return nil
}

// Resumes the job at the time given: a paused job is paused until then, resuming by itself. A one-time job that ran is made to run once
// more then, as alpha's resume --at re-arms it. A time that is zero or past resumes a paused job now and runs a one-time job that ran at
// the next look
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
		return nil, errors.New("That job has run all its runs. Change its schedule to run it again.")
	case found.Runnable():
		return nil, errors.New("That job is not paused. Pause it until a time instead, to have it resume then.")
	case !at.IsZero() && at.After(time.Now()):
		return s.change(ctx, cfg, found.ID, func(job *Job) error {
			job.ResumeAt = at
			return nil
		})
	}
	return s.Resume(ctx, cfg, found.ID)
}

// Makes a one-time job that ran run once more at the time, now for zero, as alpha's re-arm does: refused over a fire or a run that holds it
func (s *Scheduler) rearm(ctx context.Context, cfg *config.Config, id string, at time.Time) (*Job, error) {
	now := time.Now()
	if at.IsZero() || at.Before(now) {
		at = now
	}
	store := storeOf(cfg)
	job, err := s.change(ctx, cfg, id, func(job *Job) error {
		if store.held(job, now) {
			return errors.New("That job is being fired or run now. Try again once its run ended.")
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

// Resumes in place each paused job of the list whose time to resume came, by alpha's resume rule. The jobs resumed
func resumeDue(jobs []*Job, now time.Time, loc *time.Location) []*Job {
	var resumed []*Job
	for _, job := range jobs {
		if job.State != Paused || !pausing.Due(job.ResumeAt, now) {
			continue
		}
		if err := resume(job, now, loc); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("A paused job could not resume at its time")
			continue
		}
		resumed = append(resumed, job.clone())
	}
	return resumed
}
