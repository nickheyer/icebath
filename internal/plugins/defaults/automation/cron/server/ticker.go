package server

import (
	"context"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/outages"
)

// ticking looks for due jobs at once, then when a job needs a look or a change wakes it.
// It first releases the claims that ended processes left behind.
func (s *Scheduler) ticking(ctx context.Context) {
	for _, profile := range s.host.Starting() {
		if released := s.recover(ctx, s.config.In(profile)); released > 0 {
			log.Warn().Str("profile", profile).Int("fires", released).Msg("Fires of scheduled jobs a process that ended left were let go of")
		}
	}
	// A job another icebath writes into a profile this one runs wakes the sleep through the runner's watch
	s.host.Watch(s.jobFiles)
	failures := 0
	for ctx.Err() == nil {
		s.tick(ctx)
		if s.pulse.ranOut() {
			failures++
			log.Warn().Int("ticks", failures).Msg("The open files ran out while looking for jobs due, so the next look waits longer")
		} else {
			failures = 0
		}
		// Taken before idle lists the profiles, so a change after that list closes it
		shifted := s.host.Shifted()
		var t *time.Timer
		var timer <-chan time.Time
		var next time.Time
		if wait := s.idle(failures); wait > 0 {
			t = time.NewTimer(wait)
			timer, next = t.C, time.Now().Add(wait)
		}
		s.pulse.planned(next)
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-shifted:
		case <-timer:
		}
		if t != nil {
			t.Stop()
		}
	}
}

// jobFiles returns the jobs files that the last look read.
func (s *Scheduler) jobFiles() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.files)
}

// poke wakes the scheduler to look at the jobs again.
func (s *Scheduler) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// idle returns the sleep before the next look. Zero means only a wake starts the next look.
// It sleeps until the earliest job needs a look, at most one Interval while an outside clock decides for a profile.
func (s *Scheduler) idle(failures int) time.Duration {
	period := clocks.Wait(max(s.config.GetDuration(cronconfig.Tick), time.Second), failures)
	if failures > 0 {
		return period
	}
	// Each look drives an outside clock, so a profile it decides for is looked at every Interval
	capped := false
	now := time.Now()
	var earliest time.Time
	var files []string
	defer func() {
		s.mu.Lock()
		s.files = files
		s.mu.Unlock()
	}()
	for _, profile := range s.host.Starting() {
		cfg := s.config.In(profile)
		clock, _ := s.Clock(cfg)
		if !clock.Inside {
			capped = true
		}
		store := storeOf(cfg)
		files = append(files, store.path())
		jobs, err := store.Load()
		if err != nil {
			return period
		}
		holds := s.Holds(cfg)
		for _, job := range jobs {
			if at := lookAt(cfg, store, holds, job, now, !clock.Inside); !at.IsZero() && (earliest.IsZero() || at.Before(earliest)) {
				earliest = at
			}
		}
	}
	switch {
	case earliest.IsZero() && !capped:
		return 0
	case earliest.IsZero():
		return period
	}
	wait := max(time.Until(earliest), time.Second)
	if capped {
		wait = min(wait, period)
	}
	return wait
}

// lookAt returns when the job next needs a look. A zero time means never.
// A paused job waits for its resume time and a finished one for the end of its retention.
// A due job waits for its provider's hold to end, and a running one for the end of its run.
func lookAt(cfg *config.Config, store *Store, holds *outages.Book, job *Job, now time.Time, outside bool) time.Time {
	switch {
	case job.State == Paused:
		return job.ResumeAt
	case job.State == Completed && !job.LastRunAt.IsZero():
		return job.LastRunAt.Add(cfg.GetDuration(cronconfig.Retention))
	case !job.Runnable() || job.NextRunAt.IsZero():
		return time.Time{}
	}
	at := job.NextRunAt
	if outside {
		// The outside clock fires the job, so this one looks only once the run is late past the allowance (clocks.Misfired)
		misfire := cfg.GetDuration(cronconfig.Misfire)
		if misfire <= 0 || !job.Schedule.Recurring() && (misfire > clocks.Once || now.Sub(at) > clocks.Once) {
			return time.Time{}
		}
		at = at.Add(misfire)
	}
	if hold := holdOf(holds, cfg, job, now); hold != nil && hold.Until.After(at) {
		at = hold.Until
	}
	if !at.After(now) && store.held(job, now) {
		return time.Time{}
	}
	return at
}
