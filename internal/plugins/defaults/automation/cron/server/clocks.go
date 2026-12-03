package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Wait before an outside clock that ended is started again, the scheduler's own clock deciding meanwhile; how long claims hold, how early a
// fire owns its occurrence and how late a job that runs once is still fired here are alpha's, in cron/clocks
const clockRetry = time.Minute

// The clock of this process, the first of the clocks that decide when jobs fire, which the scheduler's tick runs
func (s *Scheduler) Clocks(*config.Config) []runner.Clock {
	return []runner.Clock{{Name: cronconfig.Builtin, Title: "Built in", About: "Looks for jobs due as often as Interval says", Inside: true}}
}

// One outside clock deciding for a profile: its name, what ends it, when it started, how many fires it claimed, and why it ended when it
// ended on its own
type drive struct {
	clock   string
	cancel  context.CancelFunc
	done    chan struct{}
	since   time.Time
	fired   int
	failure string
	ended   time.Time
}

// How an outside clock decides for a profile in this icebath, as Status and Doctor read it
type Driving struct {
	// Name of the clock, empty when none was started for the profile here
	Clock string
	Since time.Time
	// Fires it claimed since it started
	Fired int
	// Why it ended on its own and when, empty while it runs
	Failure string
	Ended   time.Time
}

// The clock that decides for the profile of the settings, and why the clock the scheduler's setting names does not when it doesn't: one
// that is not here, can't decide now, or ended on its own of late, the clock of this process deciding in its place meanwhile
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
		// What it lacks is asked only of a clock that decides by itself, and why it stopped only of one that lacks nothing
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

// Why the outside clock of the name ended on its own for the profile of late, empty when it did not or that was long enough ago to start
// it again
func (s *Scheduler) failing(profile, clock string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.drives[profile]
	if d == nil || d.clock != clock || d.failure == "" || time.Since(d.ended) >= clockRetry {
		return ""
	}
	return d.failure
}

// How the outside clock of the profile decides in this icebath
func (s *Scheduler) Driving(profile string) Driving {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.drives[profile]
	if d == nil {
		return Driving{}
	}
	return Driving{Clock: d.clock, Since: d.since, Fired: d.fired, Failure: d.failure, Ended: d.ended}
}

// Starts the outside clock for the profile unless it runs, after the claims a process that ended left are let go of; a clock of another
// name deciding for it before is stopped first, and one that ended on its own of late is left until its wait is over
func (s *Scheduler) drive(ctx context.Context, cfg *config.Config, clock runner.Clock) {
	profile := cfg.Profile()
	s.mu.Lock()
	current := s.drives[profile]
	if current != nil && current.clock == clock.Name && (current.failure == "" || time.Since(current.ended) < clockRetry) {
		s.mu.Unlock()
		return
	}
	if current != nil {
		current.cancel()
	}
	run, cancel := context.WithCancel(ctx)
	d := &drive{clock: clock.Name, cancel: cancel, done: make(chan struct{}), since: time.Now()}
	s.drives[profile] = d
	s.mu.Unlock()
	go func() {
		defer close(d.done)
		failure := s.decide(run, cfg, clock, d)
		if run.Err() != nil {
			return
		}
		s.mu.Lock()
		d.failure, d.ended = cmp.Or(failure, "it stopped on its own"), time.Now()
		s.mu.Unlock()
		log.Warn().Str("profile", profile).Str("scheduler", clock.Name).Msg("An outside scheduler of jobs stopped: " + d.failure)
	}()
}

// Recovers what fires of a process that ended left, then has the clock decide for the profile until it ends, answering why it ended on
// its own; a panic of the clock is its failure too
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
			log.Warn().Str("profile", cfg.Profile()).Str("scheduler", clock.Name).Err(err).Msg("An outside scheduler could not recover its fires")
		}
		recovered += closed
	}
	if recovered > 0 {
		log.Warn().Str("profile", cfg.Profile()).Str("scheduler", clock.Name).Int("fires", recovered).
			Msg("Fires of scheduled jobs a process that ended left were let go of")
	}
	if err := clock.Run(ctx, cfg, &fires{scheduler: s, config: cfg, drive: d}); err != nil {
		return err.Error()
	}
	return ""
}

// Stops the outside clock of the profile, which the clock of this process decides for now
func (s *Scheduler) drop(profile string) {
	s.mu.Lock()
	d := s.drives[profile]
	delete(s.drives, profile)
	s.mu.Unlock()
	if d != nil {
		d.cancel()
	}
}

// Stops the outside clocks of the profiles whose schedules this icebath no longer runs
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

// Stops every outside clock and waits for each to end, as the scheduler stops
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

// Whether a claim or a run holds the job: a claim made within its life by a process not known to have ended (claims.go), or the lock a
// run of it holds
func (s *Store) held(job *Job, now time.Time) bool {
	return job.Claim.Live(now, ownerGone(job.Claim)) || s.busy(job.ID)
}

// Lets go of the claims of the profile's jobs that no run holds and whose life ran out, such as those of a process that ended between its
// claim and its run, answering how many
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

// What holds a claim of this process, unique to the claim
func claimant() string {
	host, _ := os.Hostname()
	return clocks.Claimant(host, os.Getpid(), strs.Random(6))
}

// Lets go of the claim of the job made by the holder, once the run of its fire ended or never started
func (s *Scheduler) unclaim(cfg *config.Config, id, by string) {
	if by == "" {
		return
	}
	// A job removed meanwhile went with its claim, so a failure here is only worth the log
	if _, err := storeOf(cfg).Update(context.Background(), id, func(job *Job) error {
		if job.Claim != nil && job.Claim.By == by {
			job.Claim = nil
		}
		return nil
	}); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("Could not let go of the claim of a fire of a scheduled job")
	}
}

// What an outside clock fires the jobs of one profile through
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
	// A job a provider's limit holds runs next once the hold ends, so the outside clock waits for it (outages.go)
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
		// A fire of a job a provider's limit holds waits for the hold to end (outages.go); one by hand or forced goes
		if !force && !manual && f.scheduler.Holding(f.config, job) != nil {
			return jobs, nil
		}
		at, ok := clocks.Fire(job.NextRunAt, job.Fired, now, force, manual)
		if !ok {
			// The occurrence was fired already: the job's next run moves past it, as alpha's does
			if !job.NextRunAt.IsZero() && job.Fired.Equal(job.NextRunAt) && job.Schedule.Recurring() {
				f.scheduler.advance(job, now, loc)
			}
			return jobs, nil
		}
		if force && !job.Runnable() {
			// A forced fire resumes a paused job, as alpha's does
			if err := resume(job, now, loc); err != nil {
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

func (f *fires) Fire(_ context.Context, claim *runner.Claim) error {
	if claim == nil {
		return errors.New("There is no claimed fire to run.")
	}
	if !f.scheduler.start(f.config, claim.Job.ID, "", claim.By) {
		f.scheduler.unclaim(f.config, claim.Job.ID, claim.By)
		return errRunning
	}
	return nil
}

// Asks the outside clock of the profile to keep a trigger of its own for the job once it was saved, as alpha's register_job: an enabled
// job alone, nothing for the clock of this process. A failure keeps the job and says so, pausing and resuming it or editing it trying again
func (s *Scheduler) register(ctx context.Context, cfg *config.Config, job *Job) error {
	clock, _ := s.Clock(cfg)
	if clock.Inside || clock.Register == nil || job == nil || !job.Runnable() {
		return nil
	}
	if err := clock.Register(ctx, cfg, public(job)); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("scheduler", clock.Name).Str("job", job.ID).Err(err).
			Msg("A saved job could not be registered with the outside scheduler")
		return fmt.Errorf("Saved the job %s, but the scheduler %s could not register it yet: %s The job is kept, so don't make it again. "+
			"Pause and resume it, or edit it, to try again.", job.Title(), cmp.Or(clock.Title, clock.Name), strs.Lower(strs.Full(err.Error())))
	}
	return nil
}

// Wakes the built-in clock, and tells the outside clock of the profile its jobs changed, in the background, for one that keeps them
// elsewhere
func (s *Scheduler) changed(cfg *config.Config) {
	s.poke()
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
				Msg("An outside scheduler was not told the jobs changed")
		}
	})
}
