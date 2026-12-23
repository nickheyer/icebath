package server

import (
	"context"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/outages"
)

const (
	// Longest monotonic sleep before rechecking the wall clock after a machine suspend or clock step.
	wallCheck = time.Minute
	// Wall-minus-monotonic gain treated as a machine resume or forward clock step.
	resumeGap = 5 * time.Second
)

// ticking releases orphaned fire claims at startup, then runs the check loop until ctx is canceled.
func (s *Scheduler) ticking(ctx context.Context) {
	for _, profile := range s.host.Starting() {
		if released := s.recover(ctx, s.config.In(profile)); released > 0 {
			log.Warn().Str("profile", profile).Int("fires", released).Msg("Released stale job fire claims from exited process")
		}
	}
	// Watch jobs.json files for changes made by other processes.
	s.host.Watch(s.jobFiles)
	failures := 0
	for ctx.Err() == nil {
		s.tick(ctx)
		if s.pulse.ranOut() {
			failures++
			log.Warn().Int("ticks", failures).Msg("Open file limit reached while checking jobs, so the next check waits longer")
		} else {
			failures = 0
		}
		// Subscribe to profile shift notifications before listing profiles to avoid missing updates.
		shifted := s.host.Shifted()
		var t *time.Timer
		var timer <-chan time.Time
		var next time.Time
		if wait := s.idle(failures); wait > 0 {
			t = time.NewTimer(wait)
			timer, next = t.C, time.Now().Add(wait)
		}
		s.pulse.planned(next)
		s.planned(next)
		start := time.Now()
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-shifted:
		case <-timer:
		}
		if t != nil {
			t.Stop()
		}
		if now := time.Now(); ctx.Err() == nil {
			if gain := now.Round(0).Sub(start.Round(0)) - now.Sub(start); gain >= resumeGap {
				log.Info().Dur("gain", gain).Msg("Machine resumed from sleep")
			}
		}
	}
}

// jobFiles returns the jobs.json paths observed during the last tick.
func (s *Scheduler) jobFiles() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.files)
}

// poke wakes the tick loop to re-check jobs immediately.
func (s *Scheduler) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// idle computes how long to sleep before the next check, or 0 to wait solely for wake signals.
func (s *Scheduler) idle(failures int) time.Duration {
	period := clocks.Wait(max(s.config.GetDuration(cronconfig.Tick), time.Second), failures)
	if failures > 0 {
		return period
	}
	// Poll periodically while any profile uses an external clock.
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
		local := map[string]bool{}
		for _, record := range s.host.Live(profile) {
			if record.Source == Source {
				local[record.Origin] = true
			}
		}
		// Due runs of an unwritable store wait for its next probe instead of waking the loop every second (health.go).
		probe := s.probeAt(cfg)
		for _, job := range jobs {
			if !s.dispatchable(job) {
				continue
			}
			at := lookAt(cfg, store, holds, job, now, !clock.Inside, local[job.ID])
			if !probe.IsZero() && !at.IsZero() && at.Before(probe) {
				at = probe
			}
			if !at.IsZero() && (earliest.IsZero() || at.Before(earliest)) {
				earliest = at
			}
		}
	}
	// An open dispatch hold is stamped at least every holdSlack so a restart can tell how long it lasted (dispatch.go).
	if s.holds() {
		capped, period = true, min(period, holdSlack)
	}
	switch {
	case earliest.IsZero() && !capped:
		return 0
	case earliest.IsZero():
		return period
	}
	wait := min(max(time.Until(earliest), time.Second), wallCheck)
	if capped {
		wait = min(wait, period)
	}
	return wait
}

// lookAt returns when job next requires scheduler attention, or zero if none is needed. A run-now queued behind a run that ended needs it
// at once, or when a provider limit delaying the job lifts (extra.go).
func lookAt(cfg *config.Config, store *Store, holds *outages.Book, job *Job, now time.Time, outside, local bool) time.Time {
	at := scheduledAt(cfg, store, holds, job, now, outside, local)
	if !job.Queued.IsZero() && !store.busy(job.ID) {
		queued := now
		if hold := holdOf(holds, cfg, job, now); hold != nil {
			queued = hold.Until
		}
		if at.IsZero() || queued.Before(at) {
			at = queued
		}
	}
	return at
}

// scheduledAt returns when job's schedule, pause, or retention next requires scheduler attention, or zero if none is needed.
func scheduledAt(cfg *config.Config, store *Store, holds *outages.Book, job *Job, now time.Time, outside, local bool) time.Time {
	switch {
	case job.State == Paused:
		return job.ResumeAt
	case job.State == Completed && !job.LastRunAt.IsZero():
		// A zero retention keeps finished jobs, so they never need attention.
		if retention := cfg.GetDuration(cronconfig.Retention); retention > 0 {
			return job.LastRunAt.Add(retention)
		}
		return time.Time{}
	case job.Runnable() && job.Schedule.Recurring() && job.NextRunAt.IsZero() && !store.busy(job.ID), offZone(job, zone(cfg)):
		// A recurring job without a next run, or with one computed in a time zone it no longer follows, is put right at once (due).
		return now
	case !job.Runnable() || job.NextRunAt.IsZero():
		return time.Time{}
	}
	at := job.NextRunAt
	if outside {
		// In external-clock mode, only wake locally after the misfire grace period expires.
		misfire := cfg.GetDuration(cronconfig.Misfire)
		if misfire <= 0 || !job.Schedule.Recurring() && (misfire > clocks.Once || now.Sub(at) > clocks.Once) {
			return time.Time{}
		}
		at = at.Add(misfire)
	}
	if hold := holdOf(holds, cfg, job, now); hold != nil && hold.Until.After(at) {
		at = hold.Until
	}
	if !at.After(now) {
		switch {
		case job.Claim.Live(now, ownerGone(job.Claim)):
			return job.Claim.At.Add(clocks.Life)
		case store.busy(job.ID):
			if local {
				return time.Time{}
			}
			return now.Add(max(cfg.GetDuration(cronconfig.Tick), time.Second))
		}
	}
	return at
}
