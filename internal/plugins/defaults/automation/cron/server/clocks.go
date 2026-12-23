package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// clockRetry is the cooldown before restarting a failed external clock while the built-in clock handles scheduling.
const clockRetry = time.Minute

// Clocks returns the built-in scheduler clock driven by the local tick loop.
func (s *Scheduler) Clocks(*config.Config) []runner.Clock {
	return []runner.Clock{{Name: cronconfig.Builtin, Title: "Built in", About: "Checks for due jobs on the configured interval", Inside: true}}
}

// drive tracks a running external clock goroutine for a single profile.
type drive struct {
	clock   string
	cancel  context.CancelFunc
	done    chan struct{}
	since   time.Time
	fired   int
	failure string
	ended   time.Time
}

// Driving describes the state of an external clock for a profile.
type Driving struct {
	// Clock is the external clock name, or empty if none is active.
	Clock string
	Since time.Time
	// Fired is the number of job fires claimed since start.
	Fired int
	// Failure and Ended record when and why the clock stopped unexpectedly.
	Failure string
	Ended   time.Time
}

// Clock returns the active scheduler clock for cfg and a reason if an external clock fell back to the built-in clock.
func (s *Scheduler) Clock(cfg *config.Config) (runner.Clock, string) {
	builtin := s.Clocks(cfg)[0]
	named := clocks.Named(cfg.GetString(cronconfig.Scheduler))
	if named == clocks.Builtin {
		return builtin, ""
	}
	var outside runner.Clock
	var found *clocks.Clock
	for _, clock := range s.host.Clocks(cfg) {
		if clock.Name != named || clock.Inside {
			continue
		}
		outside = clock
		found = &clocks.Clock{Name: clock.Name, Title: clock.Title, Runs: clock.Run != nil}
		// Check prerequisites and recent failures only for runnable external clocks.
		if found.Runs && clock.Lacks != nil {
			found.Lacks = clock.Lacks(cfg)
		}
		if found.Runs && found.Lacks == "" {
			found.Failing = s.failing(cfg.Profile(), clock.Name)
		}
		break
	}
	chosen, why := clocks.Choose(named, clocks.Clock{Name: builtin.Name, Title: builtin.Title, Inside: true, Runs: true}, found)
	if chosen.Inside {
		return builtin, why
	}
	return outside, why
}

// failing returns the recent failure reason for clock on profile if still within the retry cooldown.
func (s *Scheduler) failing(profile, clock string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.drives[profile]
	if d == nil || d.clock != clock || d.failure == "" || time.Since(d.ended) >= clockRetry {
		return ""
	}
	return d.failure
}

// Driving returns a snapshot of the external clock state for profile.
func (s *Scheduler) Driving(profile string) Driving {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.drives[profile]
	if d == nil {
		return Driving{}
	}
	return Driving{Clock: d.clock, Since: d.since, Fired: d.fired, Failure: d.failure, Ended: d.ended}
}

// drive starts an external clock for profile unless it is already running or in retry cooldown, stopping any prior clock first.
func (s *Scheduler) drive(ctx context.Context, cfg *config.Config, clock runner.Clock) {
	profile := cfg.Profile()
	s.mu.Lock()
	current := s.drives[profile]
	if current != nil && current.clock == clock.Name && (current.failure == "" || time.Since(current.ended) < clockRetry) {
		s.mu.Unlock()
		return
	}
	var prev *drive
	if current != nil {
		current.cancel()
		prev = current
	}
	run, cancel := context.WithCancel(ctx)
	d := &drive{clock: clock.Name, cancel: cancel, done: make(chan struct{}), since: time.Now()}
	s.drives[profile] = d
	s.mu.Unlock()
	if prev != nil {
		<-prev.done
	}
	arm(cfg, clock.Name)
	// A clock that starts again ends the problem the job list reports for it.
	s.raise(cfg)
	go func() {
		defer close(d.done)
		failure := s.decide(run, cfg, clock, d)
		if run.Err() != nil {
			return
		}
		s.mu.Lock()
		d.failure, d.ended = cmp.Or(failure, "stopped unexpectedly"), time.Now()
		said := d.failure
		s.mu.Unlock()
		log.Warn().Str("profile", profile).Str("scheduler", clock.Name).Msg("External job scheduler stopped: " + said)
		s.raise(cfg)
	}()
}

// decide releases stale claims from exited processes and runs the external clock until it stops or panics.
func (s *Scheduler) decide(ctx context.Context, cfg *config.Config, clock runner.Clock, d *drive) (failure string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			failure = fmt.Sprint(recovered)
		}
	}()
	recovered := s.recover(ctx, cfg)
	if clock.Recover != nil {
		closed, err := clock.Recover(ctx, cfg)
		if err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("scheduler", clock.Name).Err(err).Msg("External scheduler failed to recover stale fires")
		}
		recovered += closed
	}
	if recovered > 0 {
		log.Warn().Str("profile", cfg.Profile()).Str("scheduler", clock.Name).Int("fires", recovered).
			Msg("Released stale job fire claims from exited process")
	}
	if err := clock.Run(ctx, cfg, &fires{scheduler: s, config: cfg, drive: d}); err != nil {
		return err.Error()
	}
	return ""
}

// drop stops the external clock for profile and waits for its driver goroutine to exit.
func (s *Scheduler) drop(profile string) {
	s.mu.Lock()
	d := s.drives[profile]
	delete(s.drives, profile)
	s.mu.Unlock()
	if d != nil {
		d.cancel()
		<-d.done
	}
}

// keep stops external clocks for profiles no longer managed by this process.
func (s *Scheduler) keep(scheduled []string) {
	held := map[string]bool{}
	for _, profile := range scheduled {
		held[profile] = true
	}
	s.mu.Lock()
	var gone []string
	for profile := range s.drives {
		if !held[profile] {
			gone = append(gone, profile)
		}
	}
	s.mu.Unlock()
	for _, profile := range gone {
		s.drop(profile)
	}
}

// halt stops all external clocks and waits for them to exit.
func (s *Scheduler) halt() {
	s.mu.Lock()
	drives := s.drives
	s.drives = map[string]*drive{}
	s.mu.Unlock()
	for _, d := range drives {
		d.cancel()
		<-d.done
	}
}

// held reports whether job has an active fire claim or an active run lock.
func (s *Store) held(job *Job, now time.Time) bool {
	return job.Claim.Live(now, ownerGone(job.Claim)) || s.busy(job.ID)
}

// recover releases expired or orphaned fire claims for cfg and returns the number released.
func (s *Scheduler) recover(ctx context.Context, cfg *config.Config) int {
	store, now, released := storeOf(cfg), time.Now(), 0
	err := store.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		for _, job := range jobs {
			if job.Claim != nil && !store.held(job, now) {
				job.Claim = nil
				released++
			}
		}
		return jobs, nil
	})
	if err != nil {
		return 0
	}
	return released
}

// claimant returns a unique identifier for a fire claim created by this process.
func claimant() string {
	host, _ := os.Hostname()
	return clocks.Claimant(host, os.Getpid(), strs.Random(6))
}

// unclaim releases the fire claim on job id if it still belongs to by.
func (s *Scheduler) unclaim(cfg *config.Config, id, by string) {
	if by == "" {
		return
	}
	// The job may have been deleted concurrently, so update errors are logged and ignored.
	if _, err := storeOf(cfg).Update(context.Background(), id, func(job *Job) error {
		if job.Claim != nil && job.Claim.By == by {
			job.Claim = nil
		}
		return nil
	}); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("Failed to release scheduled job fire claim")
	}
}

// fires adapts Scheduler operations for an external clock.
type fires struct {
	scheduler *Scheduler
	config    *config.Config
	drive     *drive
}

func (f *fires) Due(context.Context) ([]runner.Job, error) {
	jobs, err := storeOf(f.config).Load()
	if err != nil {
		return nil, err
	}
	// Delay next run until any active provider hold expires.
	holds, now := f.scheduler.Holds(f.config), time.Now()
	out := make([]runner.Job, len(jobs))
	for i, job := range jobs {
		out[i] = public(job)
		if h := holdOf(holds, f.config, job, now); h != nil && !out[i].Next.IsZero() && out[i].Next.Before(h.Until) {
			out[i].Next = h.Until
		}
	}
	return out, nil
}

func (f *fires) Claim(ctx context.Context, id string, force, manual bool) (*runner.Claim, error) {
	store, now := storeOf(f.config), time.Now()
	loc := zone(f.config)
	var claimed *runner.Claim
	err := store.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		job, err := Find(jobs, id)
		if err != nil || job.State == Completed || !force && !job.Runnable() || store.held(job, now) {
			return jobs, nil
		}
		// Respect active provider holds unless the fire is manual or forced.
		if !force && !manual && f.scheduler.Holding(f.config, job) != nil {
			return jobs, nil
		}
		at, ok := clocks.Fire(job.NextRunAt, job.Fired, now, force, manual)
		if !ok {
			// Occurrence already fired, so the recurring schedule advances past it.
			if !job.NextRunAt.IsZero() && job.Fired.Equal(job.NextRunAt) && job.Schedule.Recurring() {
				f.scheduler.advance(job, now, loc)
			}
			return jobs, nil
		}
		if force && !job.Runnable() {
			// Forced fires resume paused jobs.
			if err := resume(job, now, loc, f.config.GetDuration(cronconfig.Grace)); err != nil {
				return nil, err
			}
		}
		if !at.IsZero() {
			job.Fired = at
			if job.Schedule.Recurring() {
				f.scheduler.advance(job, now, loc)
			} else {
				job.NextRunAt = time.Time{}
			}
		}
		by := claimant()
		job.Claim = &FireClaim{At: now, By: by, Occurrence: at}
		claimed = &runner.Claim{Job: public(job), At: at, By: by}
		return jobs, nil
	})
	if err != nil || claimed == nil {
		return nil, err
	}
	f.scheduler.mu.Lock()
	f.drive.fired++
	f.scheduler.mu.Unlock()
	return claimed, nil
}

func (f *fires) Fire(ctx context.Context, claim *runner.Claim) error {
	if claim == nil {
		return errors.New("No claimed fire to run.")
	}
	// A fire that claimed no scheduled instant (a manual, forced, or early fire) is an extra run (extra.go).
	err := f.scheduler.launch(f.config, claim.Job.ID, fire{by: claim.By, at: claim.At, manual: claim.At.IsZero()})
	if err == nil {
		return nil
	}
	f.scheduler.unclaim(f.config, claim.Job.ID, claim.By)
	// An occurrence that overlaps the job's run still in progress is booked as missed, as the built-in check books it. Any other failure
	// leaves the instant unserved, and the next due check hands it back to the job (gate.go).
	if errors.Is(err, errRunning) && !claim.At.IsZero() {
		f.scheduler.overlapped(ctx, f.config, claim.Job.ID, claim.Job.Name, claim.At)
	}
	return errRunning
}

// register asks the profile's external clock to register an enabled job after saving.
func (s *Scheduler) register(ctx context.Context, cfg *config.Config, job *Job) error {
	clock, _ := s.Clock(cfg)
	if clock.Inside || clock.Register == nil || job == nil || !job.Runnable() {
		return nil
	}
	if err := clock.Register(ctx, cfg, public(job)); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("scheduler", clock.Name).Str("job", job.ID).Err(err).
			Msg("Failed to register saved job with external scheduler")
		return fmt.Errorf("Saved job %s, but scheduler %s could not register it yet: %s The job is saved, so do not recreate it. "+
			"Pause and resume it, or edit it, to retry registration.", job.Title(), cmp.Or(clock.Title, clock.Name), strs.Lower(strs.Full(err.Error())))
	}
	return nil
}

// changed wakes the built-in clock and asynchronously notifies the profile's external clock of job updates.
func (s *Scheduler) changed(cfg *config.Config) {
	s.poke()
	s.raise(cfg)
	clock, _ := s.Clock(cfg)
	if clock.Inside || clock.Changed == nil {
		return
	}
	s.host.Go(cfg.Profile(), func(ctx context.Context) {
		jobs, err := (&fires{scheduler: s, config: cfg}).Due(ctx)
		if err == nil {
			err = clock.Changed(ctx, cfg, jobs)
		}
		if err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("scheduler", clock.Name).Err(err).
				Msg("Failed to notify external scheduler of job changes")
		}
	})
}

// armedFile records, in a profile's cron folder, the external clock that last armed triggers for its jobs, so they can be removed once the
// profile moves back to the built-in clock, even after a restart.
const armedFile = "armed.json"

func (s *Store) armedPath() string { return filepath.Join(s.dir, armedFile) }

// armed is the content of armedFile.
type armed struct {
	Clock string `json:"clock"`
}

// arm records that clock arms triggers for cfg's jobs.
func arm(cfg *config.Config, clock string) {
	store := storeOf(cfg)
	if data, err := os.ReadFile(store.armedPath()); err == nil {
		var was armed
		if json.Unmarshal(data, &was) == nil && was.Clock == clock {
			return
		}
	}
	data, err := json.Marshal(armed{Clock: clock})
	if err == nil {
		err = fsx.Replace(store.armedPath(), data, 0o600)
	}
	if err != nil {
		log.Debug().Str("profile", cfg.Profile()).Str("scheduler", clock).Err(err).Msg("Failed to record the external scheduler in use")
	}
}

// disarm removes the triggers an external clock armed for cfg's jobs before the profile moved back to the built-in clock, which fires
// them now: it tells that clock the profile has no jobs. A clock no longer installed cannot be told, so only the record is dropped.
func (s *Scheduler) disarm(cfg *config.Config) {
	store := storeOf(cfg)
	data, err := os.ReadFile(store.armedPath())
	if err != nil {
		return
	}
	var was armed
	if json.Unmarshal(data, &was) != nil || was.Clock == "" {
		os.Remove(store.armedPath())
		return
	}
	var clock *runner.Clock
	for _, c := range s.host.Clocks(cfg) {
		if c.Name == was.Clock && !c.Inside {
			clock = &c
			break
		}
	}
	if clock == nil || clock.Changed == nil {
		log.Info().Str("profile", cfg.Profile()).Str("scheduler", was.Clock).Msg("External scheduler is gone, so its triggers could not be removed")
		os.Remove(store.armedPath())
		return
	}
	s.mu.Lock()
	if s.disarming[store.dir] {
		s.mu.Unlock()
		return
	}
	s.disarming[store.dir] = true
	s.mu.Unlock()
	changed := clock.Changed
	s.host.Go(cfg.Profile(), func(ctx context.Context) {
		defer func() {
			s.mu.Lock()
			delete(s.disarming, store.dir)
			s.mu.Unlock()
		}()
		if err := changed(ctx, cfg, []runner.Job{}); err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("scheduler", was.Clock).Err(err).
				Msg("Failed to remove external scheduler triggers, so the built-in scheduler fires the jobs and the removal is retried")
			return
		}
		os.Remove(store.armedPath())
		log.Info().Str("profile", cfg.Profile()).Str("scheduler", was.Clock).Msg("Removed external scheduler triggers, and the built-in scheduler fires the jobs")
	})
}
