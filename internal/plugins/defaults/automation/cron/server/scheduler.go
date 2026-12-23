package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Source is the runner source name for scheduled cron jobs.
const Source = "cron"

// Scheduler runs due cron jobs across active profiles using either the built-in ticker or an external clock, coordinating cross-process locks.
type Scheduler struct {
	config *config.Config
	host   *runner.Runner
	skills *skills.Registry
	tools  *tools.Registry
	// In-process scheduler metrics.
	pulse pulse
	mu    sync.Mutex
	// Active external clock drivers keyed by profile.
	drives map[string]*drive
	// Incident hooks and recent state transitions (incidents.go).
	told tellings
	// Provider and model registries for pinned model validation (pins.go).
	pins pinning
	// wake takes one signal when a job is created, edited, or resumed in this process.
	wake chan struct{}
	// files lists jobs.json paths observed during the last tick, guarded by s.mu.
	files []string
	// helpers holds the registries for the triage helper model (triage.go), guarded by s.mu.
	helpers helpers
	// holding maps each held store directory to the first held check of this process's ongoing dispatch hold (dispatch.go), and
	// dispatching lists the profiles the last tick started jobs for, both guarded by s.mu.
	holding     map[string]time.Time
	dispatching []string
	// health tracks job stores whose writes fail (health.go).
	health health
	// approvals holds the lifecycle guard checked when a job is saved (crud.go), guarded by s.mu.
	approvals *approvals.Approvals
	// disarming lists the job stores whose external clock triggers are being removed (clocks.go), guarded by s.mu.
	disarming map[string]bool
	// changes carries the signals that tell clients a profile's job list moved (set once by Changing before the scheduler starts).
	changes *hooks.Changes
	// removing marks the jobs, keyed by profile and job ID, that their own run removed, so that run still delivers its result (crud.go);
	// guarded by s.mu.
	removing map[string]bool
	// firing holds, by run ID, the delivery settings of each job as it was when this process fired it, so the run answers from them even
	// after the job is edited or deleted mid-run (notices.go), guarded by s.mu.
	firing map[string]launched
}

// Changing hands the scheduler the carrier it raises job list changes on, so clients refetch instead of polling.
func (s *Scheduler) Changing(changes *hooks.Changes) { s.changes = changes }

// raise tells clients that cfg's jobs or inbox changed. ids names the jobs written, and is empty after a change to many.
func (s *Scheduler) raise(cfg *config.Config, ids ...string) {
	s.changes.Raise(hooks.Change{Topic: hooks.ChangedCron, Profile: cfg.Profile(), IDs: ids})
}

func New(cfg *config.Config, host *runner.Runner, skillset *skills.Registry, toolset *tools.Registry) *Scheduler {
	return &Scheduler{config: cfg, host: host, skills: skillset, tools: toolset, drives: map[string]*drive{}, wake: make(chan struct{}, 1),
		holding: map[string]time.Time{}, health: health{down: map[string]*Degraded{}, ended: map[string]*Degraded{}}, disarming: map[string]bool{},
		removing: map[string]bool{}, firing: map[string]launched{}}
}

// Sources registers the scheduled job source, whose runs finish on their own for a while when icebath stops, because a job cut off fails
// for good.
func (s *Scheduler) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Job", Finishes: true}}
}

// Service describes the cron scheduler service metadata.
func (s *Scheduler) Service() runner.Service {
	return runner.Service{Name: "cron", Title: "Scheduled jobs", About: "Runs due jobs for configured profiles",
		Claims: true}
}

// Start checks for due jobs immediately, then on every configured tick while the service runs (ticker.go), and drives the external clock
// for each profile that uses an external clock. It returns after every external clock it started has ended.
func (s *Scheduler) Start(ctx context.Context, _ *runner.Runner) error {
	s.ticking(ctx)
	s.halt()
	// Dispatch is held from here until the scheduler runs again, in this process or the next one (dispatch.go).
	s.mu.Lock()
	stopped := s.dispatching
	s.dispatching = nil
	s.mu.Unlock()
	now := time.Now()
	for _, profile := range stopped {
		s.noteHeld(s.config.In(profile), now)
	}
	return nil
}

// Blueprints returns a copy of the built-in cron blueprint catalog.
func (s *Scheduler) Blueprints(*config.Config) []runner.Blueprint {
	return slices.Clone(catalog)
}

func zone(cfg *config.Config) *time.Location {
	if z, err := cfg.Zone(); err == nil && z != nil {
		return z
	}
	return time.Local
}

// tick checks all active profiles for due jobs, launching external clocks where configured and catching up jobs past their misfire grace.
func (s *Scheduler) tick(ctx context.Context) error {
	s.pulse.ticked(false)
	read := true
	profiles := s.host.Starting()
	scheduled := s.host.Scheduled()
	now := time.Now()
	// Paused profiles hold dispatch, and profiles that start jobs again end their hold (dispatch.go).
	for _, profile := range scheduled {
		if s.host.Held(profile) != "" {
			s.noteHeld(s.config.In(profile), now)
		}
	}
	s.forgetStores(scheduled)
	s.mu.Lock()
	s.dispatching = profiles
	s.mu.Unlock()
	for _, profile := range profiles {
		cfg := s.config.In(profile)
		s.noteDispatching(cfg, now)
		clock, why := s.Clock(cfg)
		if clock.Inside {
			s.drop(profile)
			// The profile moved back to the built-in clock, so triggers an external clock armed for its jobs are removed (clocks.go).
			if why == "" {
				s.disarm(cfg)
			}
			ok, _ := s.due(ctx, cfg, false)
			read = ok && read
			continue
		}
		s.drive(ctx, cfg, clock)
		ok, _ := s.due(ctx, cfg, true)
		read = ok && read
	}
	s.keep(profiles)
	if read {
		s.pulse.ticked(true)
	}
	return nil
}

// running returns the path to the per-job active-run lock file.
func (s *Store) running(id string) string { return filepath.Join(s.dir, "running", id+".lock") }

// busy reports whether job id is currently running in any process.
func (s *Store) busy(id string) bool {
	if _, err := os.Stat(s.running(id)); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	release, free, err := fsx.TryLock(s.running(id))
	if err != nil {
		return false
	}
	if free {
		release()
		return false
	}
	return true
}

// due evaluates a profile's jobs, advances next run times atomically, and starts due runs. It reports whether the job store could be
// read, and how many runs it started, and writes the profile's scheduler heartbeat (heartbeat.go).
func (s *Scheduler) due(ctx context.Context, cfg *config.Config, outside bool) (read bool, started int) {
	var fault error
	defer func() { s.beat(cfg, read, fault) }()
	store := storeOf(cfg)
	now := time.Now()
	loc := zone(cfg)
	var firing []*Job
	// Counters for skipped late runs, caught-up late runs, and missed external clock runs.
	skipped, caught, missed := 0, 0, 0
	// Occurrences skipped with catch-up off, and occurrences collapsed into one catch-up run, booked as missed rows after the save.
	var lapsed []lapse
	// Run-nows queued while their job was running, started once the save claims them.
	var queued []queuedRun
	// Skip jobs delayed by active provider rate-limit delays. A catch-up run follows when the delay expires.
	holds := s.Holds(cfg)
	// Unpause jobs with an elapsed ResumeAt timestamp.
	var resumed []*Job
	// One-time jobs retired past their grace window without running.
	var retired []*Job
	// Fast path: skip locking and writing if no job needs updates.
	listed, err := store.Load()
	loaded := err == nil
	var waiting []*Job
	var strands map[string]strand
	retention := cfg.GetDuration(cronconfig.Retention)
	// Upkeep that starts no run but still needs a save: a finished job past its retention, a recurring job left without a next run, or a
	// next run computed in a time zone the job no longer follows.
	upkeep := false
	if loaded {
		// An occurrence dispatched but never booked by a run is settled first (gate.go).
		strands = s.stranded(cfg, store, listed)
		for _, job := range listed {
			upkeep = upkeep || expired(job, now, retention) || offZone(job, loc) ||
				job.Runnable() && job.Schedule.Recurring() && job.NextRunAt.IsZero() && !store.busy(job.ID)
			if _, back := strands[job.ID]; back || startable(store, job) && holdOf(holds, cfg, job, now) == nil && s.dispatchable(job) {
				waiting = append(waiting, job)
				continue
			}
			// An agent job this process cannot run is due only until its hold is recorded (gate.go).
			if at := lookAt(cfg, store, holds, job, now, outside, false); !at.IsZero() && !at.After(now) &&
				(s.dispatchable(job) || job.LastFireError != sessionless) {
				waiting = append(waiting, job)
			}
		}
		if len(waiting) == 0 && !upkeep {
			// Nothing due, so no dispatch save will end an outage: probe a degraded store instead (health.go).
			s.recheck(ctx, cfg)
			return true, 0
		}
		// A store known to be unwritable holds its due runs until a probe sees it accept writes (health.go).
		if s.blocked(cfg, waiting) {
			return true, 0
		}
	}
	saved, err := store.commit(ctx, func(jobs []*Job) ([]*Job, error) {
		resumed = resumeDue(jobs, now, loc, cfg.GetDuration(cronconfig.Grace))
		kept := jobs[:0]
		for _, job := range jobs {
			if expired(job, now, retention) {
				store.forget(job.ID)
				continue
			}
			kept = append(kept, job)
			if was := job.NextRunAt; rezone(job, now, loc) {
				log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Time("was", was).Time("next", job.NextRunAt).
					Msg("Time zone changed since the job's next run was set, so the run moved to keep its wall clock time")
			}
			if !store.busy(job.ID) && exhaust(job, now, loc) {
				log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Str("state", job.State).Time("next", job.NextRunAt).
					Msg("Recurring job had no next run, so it got its next occurrence or finished")
			}
			if found, back := strands[job.ID]; back && restore(cfg, store, job, found, now) {
				log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Time("due", found.fired).
					Msg("Dispatched run never started, so its scheduled instant went back to the job")
			}
			// A run-now queued while the job was running starts now that the run ended, unless a provider limit delays the job or this
			// process cannot run it. Claiming it here keeps it from starting twice.
			if startable(store, job) && holdOf(holds, cfg, job, now) == nil && s.dispatchable(job) {
				queued = append(queued, queuedRun{id: job.ID, extra: job.ManualRunPrompt, report: job.QueuedReport, author: job.QueuedAuthor,
					place: job.QueuedPlace, asked: job.QueuedAsked, keys: job.QueuedKeys})
				job.Queued, job.ManualRunPrompt, job.QueuedReport, job.QueuedKeys = time.Time{}, "", nil, nil
				job.QueuedAuthor, job.QueuedPlace, job.QueuedAsked = nil, "", ""
			}
			if !job.Runnable() || job.NextRunAt.IsZero() || job.NextRunAt.After(now) || store.held(job, now) ||
				holdOf(holds, cfg, job, now) != nil {
				continue
			}
			// A one-time job that comes due while an extra run of it is in progress waits for that run to end and fires then, instead of
			// being booked as overlapped and lost.
			if job.Schedule.Kind == KindOnce && store.busy(job.ID) {
				continue
			}
			// Hold agent jobs where there are no sessions to run them, without moving their due instant (gate.go).
			if !s.dispatchable(job) {
				if job.LastFireError != sessionless {
					job.LastFireError, job.LastFireErrorAt = sessionless, now
				}
				continue
			}
			catchUp := catchesUp(cfg, job)
			allowed := grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, loc))
			late := now.Sub(job.NextRunAt) > allowed
			// In external-clock mode, only fire runs that exceeded the misfire grace period.
			if outside && !clocks.Misfired(job.NextRunAt, now, cfg.GetDuration(cronconfig.Misfire), job.Schedule.Recurring()) {
				continue
			}
			// A one-time job past its grace runs late only when the job itself opts into catch-up, it came due during a dispatch hold
			// whose end restarts its grace (dispatch.go), or a store outage held it (health.go). Otherwise it is retired as missed.
			if !outside && late && job.Schedule.Kind == KindOnce && (job.CatchUp == nil || !*job.CatchUp) &&
				now.Sub(graceStart(store.dir, job.NextRunAt, allowed)) > allowed && !s.covered(cfg, job.NextRunAt, allowed) {
				job.Fired = job.NextRunAt
				job.State, job.NextRunAt, job.LastRunAt, job.LastStatus = Completed, time.Time{}, now, statusMissed
				job.LastError = keptError(cfg, missedError(job.Fired, allowed))
				retired = append(retired, job)
				continue
			}
			// An occurrence a run already completed, such as one handed back by a restored older job store, is consumed without a new
			// run (occurrences.go).
			if s.servedSlot(cfg, job, job.NextRunAt) {
				if job.Schedule.Recurring() {
					s.advance(job, now, loc)
				} else {
					job.State, job.NextRunAt = Completed, time.Time{}
				}
				continue
			}
			prior := job.Fired
			job.Fired = job.NextRunAt
			if job.Schedule.Recurring() {
				s.advance(job, now, loc)
			} else {
				job.NextRunAt = time.Time{}
			}
			if outside {
				missed++
				firing = append(firing, job)
				continue
			}
			if late && !catchUp && job.Schedule.Recurring() {
				// Skip recurring runs past grace when catch-up is disabled, and record every skipped occurrence.
				skipped++
				count, capped := slots(job.Schedule, job.Fired, now, jobZone(job, loc))
				lapsed = append(lapsed, lapse{job: job.clone(), first: job.Fired, count: count, capped: capped, detail: "Skipped because " +
					"icebath was not starting jobs when they came due, and catch-up is off for this job. Next run " + nextWords(job.NextRunAt) + "."})
				// No run serves a skipped instant, so the job does not show it as fired and waiting to be booked (gate.go).
				job.Fired = prior
				continue
			}
			if late && job.Schedule.Recurring() {
				// One catch-up run serves every missed occurrence. The others are booked as missed so run history shows the gap.
				if count, capped := slots(job.Schedule, job.Fired, now, jobZone(job, loc)); count > 1 {
					lapsed = append(lapsed, lapse{job: job.clone(), first: job.Fired, count: count - 1, capped: capped,
						detail: "Collapsed into one catch-up run."})
				}
			}
			if late {
				caught++
			}
			firing = append(firing, job)
		}
		return kept, nil
	})
	if err != nil && loaded && unwritable(err) {
		// The jobs were read, but the advance could not be saved: hold the due runs rather than start them unrecorded (health.go).
		s.failedWrite(cfg, err, "due runs were not started", "advance", waiting)
		fault = err
		return true, 0
	}
	if err != nil {
		s.pulse.failed(cfg.Profile(), err)
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to read scheduled jobs")
		fault = err
		return false, 0
	}
	if saved {
		s.savedWrite(cfg)
		s.scanned(cfg)
		s.raise(cfg)
	}
	for _, job := range retired {
		s.retired(cfg, store, job)
	}
	// Record pulse metrics only after job state updates are persisted.
	for range skipped {
		s.pulse.lateRun(cfg.Profile(), false)
	}
	for _, l := range lapsed {
		detail := l.detail
		if l.capped {
			detail += fmt.Sprintf(" Counting stopped at %d, so more occurrences may have been missed.", slotsMost)
		}
		if err := s.host.Missed(cfg, Source, l.job.ID, l.job.Title(), l.count, l.first, detail); err != nil {
			log.Warn().Str("job", l.job.ID).Err(err).Msg("Failed to record missed scheduled runs in ledger")
		}
	}
	if caught > 0 {
		// The profile's catch-up count is kept across restarts, so the metric counts every catch-up, not only this process's.
		s.pulse.caughtUp(cfg.Profile(), store.catchUp(caught))
	}
	for range missed {
		s.pulse.firedHere(cfg.Profile())
	}
	if missed > 0 {
		log.Warn().Str("profile", cfg.Profile()).Int("jobs", missed).
			Msg("External scheduler missed the grace window of scheduled jobs, so icebath fires them")
	}
	for _, job := range resumed {
		log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Msg("Paused job resumed at scheduled time")
		if err := s.register(ctx, cfg, job); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("Failed to register resumed job with external scheduler")
		}
	}
	if len(resumed) > 0 {
		s.changed(cfg)
	}
	for _, job := range firing {
		if s.fired(ctx, cfg, job) {
			started++
		}
	}
	for _, w := range queued {
		if s.dequeued(ctx, cfg, w) {
			started++
		}
	}
	return true, started
}

// lapse is a run of missed occurrences of a job to book in the run ledger: how many from first, whether counting stopped early, and why.
type lapse struct {
	job    *Job
	first  time.Time
	count  int
	capped bool
	detail string
}

// nextWords formats a job's next run for a missed-run note.
func nextWords(next time.Time) string {
	if next.IsZero() {
		return "not scheduled"
	}
	return "at " + next.Local().Format("Mon 2 Jan 15:04")
}

// fired starts the run of a job whose due instant was just advanced and reports whether it started. An instant the run cannot serve is
// never dropped silently: an overlap with the job's run still in progress is recorded as missed, and a run lock that cannot be taken hands
// the instant back.
func (s *Scheduler) fired(ctx context.Context, cfg *config.Config, job *Job) bool {
	err := s.launch(cfg, job.ID, fire{at: job.Fired})
	switch {
	case err == nil:
		return true
	case errors.Is(err, errRunning):
		s.overlapped(ctx, cfg, job.ID, job.Title(), job.Fired)
	default:
		if unwritable(err) {
			s.failedWrite(cfg, err, "a due run was not started", "advance", []*Job{job})
		}
		s.unstarted(ctx, cfg, job.ID, job.Fired, "Its run lock could not be taken ("+strs.Line(err.Error())+"), so it did not start. It runs at the next check.")
	}
	return false
}

// overlapped books the occurrence at of job id as missed because the job's previous run was still running, and clears it from the job
// so it does not wait to be booked by a run that never serves it.
func (s *Scheduler) overlapped(ctx context.Context, cfg *config.Config, id, title string, at time.Time) {
	if err := s.host.Missed(cfg, Source, id, title, 1, at, "Skipped because the job's previous run was still running."); err != nil {
		log.Warn().Str("job", id).Err(err).Msg("Failed to record missed scheduled run in ledger")
	}
	if at.IsZero() {
		return
	}
	if _, err := storeOf(cfg).Update(context.WithoutCancel(ctx), id, func(job *Job) error {
		if job.Fired.Equal(at) {
			job.Fired = time.Time{}
		}
		return nil
	}); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("Failed to clear a missed occurrence from its job")
	}
}

// missedError explains why a one-time job due at due was retired without running.
func missedError(due time.Time, allowed time.Duration) string {
	return fmt.Sprintf("This one-time job was due at %s and did not run within its %s grace window, because icebath was not running or "+
		"not starting jobs then. It was retired without running. Resume it with a new time, or run it now, to schedule it again.",
		due.Local().Format("Mon 2 Jan 15:04"), strs.Span(allowed))
}

// retired records a one-time job retired past its grace window: a missed row in the run ledger and a saved output explaining it, so the
// job does not just vanish.
func (s *Scheduler) retired(cfg *config.Config, store *Store, job *Job) {
	log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Time("due", job.Fired).Msg("One-time job missed its grace window and was retired")
	s.pulse.lateRun(cfg.Profile(), false)
	if err := s.host.Missed(cfg, Source, job.ID, job.Title(), 1, job.Fired, "One-time run past its grace window, and catch-up is off for this job."); err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to record missed scheduled run in ledger")
	}
	text := fmt.Sprintf("# %s\n\nRetired without running at %s.\n\n%s\n", strs.Line(job.Title()), job.LastRunAt.Format("Mon Jan 2 15:04 MST"),
		missedError(job.Fired, grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, zone(cfg)))))
	if _, err := store.keep(job, job.LastRunAt, text, cfg.GetInt(cronconfig.Outputs)); err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save the missed run note")
	}
	s.changed(cfg)
}

// exhaust gives a runnable recurring job without a next run its next occurrence after now, or completes it when its schedule has none
// left, such as a cron expression whose years have passed, so the job never stays scheduled without running. It reports whether it
// changed the job.
func exhaust(job *Job, now time.Time, loc *time.Location) bool {
	if !job.Runnable() || !job.Schedule.Recurring() || !job.NextRunAt.IsZero() {
		return false
	}
	if next, err := NextRun(job.Schedule, time.Time{}, now, jobZone(job, loc), job.Repeat.Completed); err == nil && !next.IsZero() {
		job.NextRunAt = next
		return true
	}
	job.State = Completed
	if job.LastError == "" {
		job.LastError = "This job's schedule has no occurrence left, so it has finished. Edit its schedule to run it again."
	}
	return true
}

// expired reports whether job finished more than retention ago, so it is removed. A zero retention keeps finished jobs.
func expired(job *Job, now time.Time, retention time.Duration) bool {
	return retention > 0 && job.State == Completed && !job.LastRunAt.IsZero() && now.Sub(job.LastRunAt) > retention
}

// offZone reports whether the next run of a runnable cron job was computed in a time zone other than the one the job follows, such as
// after the profile's time zone changed. Every computed cron instant carries the offset of the zone it was computed in, so the offset at
// the same instant in the job's zone tells them apart, across daylight saving changes too. A parked retry or quota catch-up instant is
// off the schedule on purpose and never counts.
func offZone(job *Job, loc *time.Location) bool {
	if !job.Runnable() || job.Schedule.Kind != KindCron || job.NextRunAt.IsZero() || job.Retry != nil && job.NextRunAt.Equal(job.Retry.At) ||
		!job.QuotaHoldUntil.IsZero() && job.NextRunAt.Equal(job.QuotaHoldUntil) {
		return false
	}
	_, have := job.NextRunAt.Zone()
	_, want := job.NextRunAt.In(jobZone(job, loc)).Zone()
	return have != want
}

// rezone moves the next run of a cron job whose time zone changed since it was computed (offZone) to keep the wall clock time its
// schedule means: the next occurrence after now in the job's zone. A next run already due fires as it is when its own wall clock time
// in the job's zone has passed too, so the occurrence is not lost. One whose wall clock time is still ahead moves forward. It reports
// whether it changed the job.
func rezone(job *Job, now time.Time, loc *time.Location) bool {
	if !offZone(job, loc) {
		return false
	}
	z := jobZone(job, loc)
	at := job.NextRunAt
	if !at.After(now) && !time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), 0, z).After(now) {
		job.NextRunAt = at.In(z)
		return true
	}
	// A schedule with no occurrence left in the new zone leaves no next run, so the job is finished (exhaust).
	next, err := NextRun(job.Schedule, time.Time{}, now, z, job.Repeat.Completed)
	if err != nil {
		next = time.Time{}
	}
	job.NextRunAt = next
	return true
}

// advance updates job.NextRunAt to the next scheduled occurrence after now.
func (s *Scheduler) advance(job *Job, now time.Time, loc *time.Location) {
	next, err := NextRun(job.Schedule, time.Time{}, now, jobZone(job, loc), job.Repeat.Completed)
	if err != nil {
		next = time.Time{}
	}
	job.NextRunAt = next
}

func jobZone(job *Job, loc *time.Location) *time.Location {
	if job.Timezone != "" {
		if z, err := time.LoadLocation(job.Timezone); err == nil {
			return z
		}
	}
	return loc
}

// fire describes why a job run starts: one-time context, the external clock claim it serves, and the scheduled instant it serves (zero
// for manual and event runs). manual marks an extra run asked for by hand (extra.go), which serves no scheduled occurrence. report, when
// set, is called once with the outcome after the run is booked and its delivery settles, or with the reason it did not run.
type fire struct {
	extra, by string
	at        time.Time
	manual    bool
	// keys lists event deduplication keys handled by this run (runner.Request.Events).
	keys   []string
	report func(ctx context.Context, done Done)
	// author, when set, is the chat user who started this extra run with one-time context from the chat app whose tool surface is place:
	// the run acts for them and keeps to their limits there, as a job they made does (Job.Author). asked is the session of the chat
	// that decides whether they may still start it (Job.Asked).
	author *tools.Author
	place  string
	asked  string
}

// Done summarizes a finished job run for whoever started it by hand.
type Done struct {
	// Status is the run outcome (ok, error, silent, no_change, stopped or busy) and Failure explains a failure.
	Status, Failure string
	// Session is the run's session, and Calls counts the model calls that answered.
	Session string
	Calls   int
	// Problems lists delivery failures, and Reached reports that a delivery target other than local received the result.
	Problems string
	Reached  bool
}

// launch acquires the job run lock and executes the job asynchronously, reporting why the run did not start: errRunning when another
// run of the job holds its lock, or the lock error.
func (s *Scheduler) launch(cfg *config.Config, id string, f fire) error {
	release, free, err := fsx.TryLock(storeOf(cfg).running(id))
	switch {
	case err != nil:
		return err
	case !free:
		return errRunning
	}
	if f.report != nil {
		f.report = onceReport(f.report)
	}
	// The job is running from here, and stops running once its lock is released, so clients hear both.
	s.raise(cfg, id)
	s.host.Go(cfg.Profile(), func(ctx context.Context) {
		// Re-evaluate schedules once the run finishes and releases its lock.
		defer s.raise(cfg, id)
		defer s.poke()
		defer release()
		defer s.unclaim(cfg, id, f.by)
		if err := s.run(ctx, cfg, id, f); err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("Scheduled job failed to start")
			if f.report != nil {
				f.report(ctx, Done{Status: statusError, Failure: strs.Full(err.Error())})
			}
		}
	})
	return nil
}

// onceReport wraps report so only its first call runs.
func onceReport(report func(ctx context.Context, done Done)) func(ctx context.Context, done Done) {
	var once sync.Once
	return func(ctx context.Context, done Done) {
		once.Do(func() { report(ctx, done) })
	}
}

// outcome stores the result of a single job execution.
type outcome struct {
	status, answer, failure string
	silent                  bool
	session                 string
	// kind marks a failure whose notice says more than its error: failScript or failBlocked (failurecopy.go).
	kind string
	// Additional retry and provider-hold context appended to failure alerts (outages.go).
	more string
}

// Run outcome status constants.
const (
	statusOK      = "ok"
	statusError   = "error"
	statusSilent  = "silent"
	statusNoWake  = "no_change"
	statusStopped = "stopped"
	// Target session was busy with an active turn.
	statusBusy = "busy"
	// One-time run passed its grace window without running and was retired.
	statusMissed = "missed"
)

// session returns the job's attached session ID if it still exists in the same profile.
func (s *Scheduler) session(ctx context.Context, cfg *config.Config, job *Job) string {
	if !job.Attach || job.Session == "" {
		return ""
	}
	store, err := s.host.Store(cfg)
	if err != nil {
		return ""
	}
	found, err := store.Get(ctx, job.Session)
	if errors.Is(err, sessions.ErrNotFound) || (err == nil && found.GetProfile() != cfg.Profile()) {
		return ""
	}
	return job.Session
}

// Speed returns the effective provider speed tier for job, defaulting to the jobs setting or normal.
func Speed(cfg *config.Config, job *Job) string {
	return cmp.Or(job.Speed, strings.TrimSpace(cfg.GetString(cronconfig.Speed)), provider.SpeedNormal)
}

// run executes a job end-to-end: pre-run script/monitor, runner execution, state/incident updates, and result delivery.
func (s *Scheduler) run(ctx context.Context, cfg *config.Config, id string, f fire) error {
	store := storeOf(cfg)
	jobs, err := store.Load()
	if err != nil {
		return err
	}
	job, err := Find(jobs, id)
	if err != nil {
		return err
	}
	if f.manual {
		f = s.claimQueued(ctx, cfg, job, f)
	}
	// The one-time context of this run. A run-now queued on the job keeps its own until it starts.
	job.ManualRunPrompt = f.extra
	started := time.Now()
	// Early outcome if pre-run checks or scripts short-circuit execution.
	var early outcome
	promptText := ""
	// Resolve model and provider as a pair from the job or fall back to jobs settings.
	model, provider := job.Model, job.Provider
	if model == "" && provider == "" {
		model, provider = cfg.GetString(cronconfig.Model), cfg.GetString(cronconfig.Provider)
	}
	// The job's delivery settings and caller limits as it fires, which its runs answer from until they end however the job changes meanwhile.
	author, place, asked := job.Author, job.Place, job.asked()
	if f.author != nil {
		author, place, asked = f.author, f.place, f.asked
	}
	snapshot := launched{deliver: job.Deliver, place: place, asked: asked}
	if author != nil {
		copied := *author
		snapshot.author = &copied
	}
	if job.Origin != nil {
		origin := *job.Origin
		snapshot.origin = &origin
	}
	var firedRuns []string
	defer func() { s.forgetRuns(firedRuns) }()
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: job.ID, Title: job.Title(), Directory: fsx.ExpandHome(job.Workdir),
		Display: job.Prompt, Model: model, Provider: provider, Effort: job.ReasoningEffort, Skills: job.Skills, Unattended: true, Limit: job.Limit,
		Settings: toolsconfig.JobSettings(job.Writable),
		// Use job speed, falling back to jobs settings or normal (never the profile's interactive Speed).
		Speed: Speed(cfg, job),
		// Suppress mid-run deliveries since the final answer is delivered once on completion.
		Promised: job.Deliver,
		// Identify this execution as a scheduled cron run under the cron principal.
		Worker: string(workers.KindCron), Principal: authority.CronPrincipal,
		// Record the scheduled instant served in the run ledger, so a check after a restart can tell the occurrence reached the runner.
		Occurrence: f.at,
		// And the events the run was asked for, so whoever sent one finds the run it started.
		Events: f.keys,
		Prepare: func(ctx context.Context, run *runner.Run) (string, *runner.Reply, error) {
			// Bind the request ID to the job and run ID for ledger tracking.
			run.RequestID = authority.CronRequest(job.ID, run.ID)
			firedRuns = s.remember(firedRuns, run.ID, snapshot)
			early, promptText = s.prepare(ctx, cfg, store, job, jobs, author, asked)
			if early.status != "" {
				return "", &runner.Reply{Text: early.answer, Failure: early.failure, Quiet: early.silent}, nil
			}
			return promptText, nil, nil
		}}
	if request.Session = s.session(ctx, cfg, job); request.Session != "" {
		request.WhenIdle = true
	}
	if job.EnabledToolsets != nil {
		request.Toolsets, request.Restricted = s.held(cfg, *job.EnabledToolsets), true
	}
	// A job a chat user made, or a run a chat user started with context of their own, acts for them and keeps to the tools their chat app
	// gives them.
	if author != nil {
		request.Author = *author
		request.Toolsets, request.Restricted = s.bounded(cfg, place, request.Toolsets, request.Restricted), true
	}
	// Delegate unreachable retries to the backoff ladder. Pinned jobs do not fall back to other models (pins.go).
	request.Rerun = repeatable(job, f) && rerun(cfg, job, started)
	request.Pinned = pausing.Pinned(job.Provider, job.Model)
	reaching := outageOf(job, f)
	// A recurring occurrence an extra run displaced, booked as missed once the run is (extra.go).
	var displaced time.Time
	ran, err := s.host.Run(ctx, request)
	if why := notStarted(ran, err); why != "" {
		// Nothing ran, so no run is booked. A scheduled instant goes back to the job for the next check, here or in the next process.
		s.unstarted(ctx, cfg, job.ID, f.at, why)
		if f.report != nil {
			f.report(ctx, Done{Status: statusError, Failure: why})
		}
		return nil
	}
	result := early
	switch {
	case errors.Is(err, runner.ErrBusy):
		result = outcome{status: statusBusy}
	case err != nil:
		result = outcome{status: statusError, failure: strs.Full(err.Error())}
	case early.status == "":
		result = judged(ran.Reply)
	}
	output := ""
	if result.status != statusBusy {
		kept, err := store.keep(job, started, record(job, started, result.status, promptText, cmp.Or(result.answer, result.failure)),
			cfg.GetInt(cronconfig.Outputs))
		if err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save scheduled job output")
		}
		output = kept
	}
	// Update failure incidents and determine whether to send an alert.
	notice := true
	var incident *incidents.Incident
	switch result.status {
	case statusError:
		incident, notice = s.failedRun(ctx, cfg, job, result.failure, output)
	case statusOK, statusSilent, statusNoWake:
		s.recovered(ctx, cfg, job)
	}
	if result.status != statusBusy {
		s.outaged(ctx, cfg, job, ran, result, &reaching)
	}
	// The run is booked even when icebath is stopping, so a contended store lock waits instead of dropping the booking.
	_, err = store.Update(context.WithoutCancel(ctx), job.ID, func(stored *Job) error {
		// An extra run does not stamp its start past a fired instant no run booked yet, so the due check still sees that instant as
		// unbooked and settles it (gate.go).
		if !f.manual || !stored.Fired.After(stored.LastRunAt) {
			stored.LastRunAt = started
		}
		stored.LastStatus = result.status
		stored.LastError = keptError(cfg, result.failure)
		stored.LastDeliveryError = ""
		stored.LastFireError, stored.LastFireErrorAt = "", time.Time{}
		stored.MonitorState = job.MonitorState
		if stored.Attach && ran != nil && result.session != "" {
			stored.Session = result.session
		}
		switch result.status {
		case statusError:
			stored.FailureStreak++
		case statusBusy:
			return nil
		case statusStopped:
			// A stop someone asked for is not a failure: it neither extends nor ends a failure streak, and leaves no failure on the job.
			stored.LastError = ""
		default:
			stored.FailureStreak = 0
		}
		// A schedule edited during the run belongs to the edit: the run served the old schedule, so it neither parks a retry or quota
		// catch-up on the new one nor spends or completes a one-time run the edit just scheduled.
		edited := stored.Timezone != job.Timezone || !stored.Schedule.same(job.Schedule)
		if edited {
			reaching.fired, reaching.retried, reaching.recovering, reaching.repeatable = false, false, false, false
		}
		fresh := edited && stored.Schedule.Kind == KindOnce
		// Retries on the backoff ladder repeat the original run and do not increment Repeat.Completed, and an extra run serves no
		// occurrence: it neither spends a run of the repeat budget nor completes a one-time job.
		if result.status != statusStopped && !reaching.retried && !f.manual && !fresh {
			stored.Repeat.Completed++
		}
		if !f.manual && !fresh && ((stored.Repeat.Times != nil && stored.Repeat.Completed >= *stored.Repeat.Times) ||
			stored.Schedule.Kind == KindOnce) {
			stored.State, stored.NextRunAt = Completed, time.Time{}
		}
		// Update NextRunAt for any pending retry or quota delay, and suppress alerts while retries remain pending.
		reaching.plan(cfg, stored, time.Now())
		if f.manual && stored.Retry == nil && stored.QuotaHoldUntil.IsZero() {
			displaced = settleExtra(stored, time.Now(), zone(cfg))
		}
		// A recurring schedule with no occurrence left, such as a cron expression whose years have passed, has finished.
		exhaust(stored, time.Now(), zone(cfg))
		if stored.Retry != nil {
			notice = false
		}
		if result.status == statusError && notice {
			stored.LastAlertAt = time.Now()
		}
		return nil
	})
	_, removed := errors.AsType[missingJob](err)
	if removed {
		// The output this run saved and the incident it opened after the removal cleared the job's records go too.
		store.forget(job.ID)
		s.forgetIncidents(context.WithoutCancel(ctx), cfg, job.ID)
		if !s.removedBySelf(cfg, job.ID) {
			// Someone else removed the job during its run, which also stopped the run: there is no job left to book or announce it on.
			log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Msg("Job was removed during its run, so its result was not booked")
			if f.report != nil {
				f.report(ctx, Done{Status: statusStopped, Failure: "The job was removed during its run."})
			}
			return nil
		}
		// The run removed its own job, as a job told to stop itself once its work is done does: there is nothing left to book, but the
		// result of the work it finished is still delivered.
		log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Msg("Job removed itself during its run, so its result is still delivered")
		incident = nil
	} else if err != nil {
		if unwritable(err) {
			s.failedWrite(cfg, err, "a finished run was not booked on its job", "finish", nil)
		}
		return err
	} else {
		s.savedWrite(cfg)
	}
	s.raise(cfg, job.ID)
	if !displaced.IsZero() {
		s.overlapped(ctx, cfg, job.ID, job.Title(), displaced)
	}
	if reaching.parked || f.manual {
		s.changed(cfg)
	}
	if result.status == statusError {
		result.more = strings.TrimSpace(reaching.said(cfg, job, time.Now()) + "\n\n" + pinnedNote(job, ran))
	}
	if result.status != statusBusy {
		s.pulse.ended(JobEnd{Profile: cfg.Profile(), Job: job.ID, Status: result.status, Failure: result.failure, Started: started,
			Ended: time.Now()})
	}
	s.deliver(cfg, ran, job, result, incident, notice, func(problems string, reached bool) {
		if f.report == nil {
			return
		}
		done := Done{Status: result.status, Failure: result.failure, Session: result.session, Problems: problems, Reached: reached}
		if ran != nil {
			done.Calls = ran.Reply.Answered
		}
		f.report(ctx, done)
	})
	return nil
}

// refusedEvery is the failure of a run whose every tool call was refused before it ran.
const refusedEvery = "Every tool call in this run was refused before it ran (by a plugin, guardrail, scope, terminal guard, or approval " +
	"policy), so no work was done."

// judged classifies an agent reply into a job outcome.
func judged(reply runner.Reply) outcome {
	result := outcome{session: reply.Session, answer: reply.Text}
	first, rest, _ := strings.Cut(strings.TrimSpace(reply.Text), "\n")
	switch {
	case reply.Stopped && reply.Failure != "" && !reply.Waiting:
		result.status, result.failure = statusStopped, reply.Failure
	case reply.Failure != "":
		result.status, result.failure = statusError, reply.Failure
	case strings.TrimSpace(first) == Failure:
		result.status, result.failure, result.answer = statusError, cmp.Or(strings.TrimSpace(rest), "Job reported failure."), ""
	case reply.Attempted > 0 && reply.Refused == reply.Attempted:
		log.Info().Strs("tools", reply.RefusedNames).Msg("Job run refused every tool call")
		result.status, result.failure = statusError, refusedEvery
	case reply.Quiet || runner.IsSilent(reply.Text):
		result.status, result.silent = statusSilent, true
	case strings.TrimSpace(reply.Text) == "":
		result.status, result.failure = statusError, "Agent finished without producing a response."
	default:
		result.status = statusOK
	}
	return result
}

// prepare runs preflight checks, pre-run scripts, monitors, and prompt assembly/scanning.
func (s *Scheduler) prepare(ctx context.Context, cfg *config.Config, store *Store, job *Job, jobs []*Job, author *tools.Author,
	asked string) (outcome, string) {
	// A run that acts for a chat user starts only while their chat still accepts them, as a message from them would be: both the user
	// who made the job and any user who started this run with context of their own, in their respective chats.
	if job.Author != nil {
		if made := job.asked(); made != "" {
			if why := s.host.Refuses(ctx, cfg, made, *job.Author); why != "" {
				return outcome{status: statusError, failure: strings.TrimSpace(why), kind: failBlocked}, ""
			}
		}
	}
	if author != nil && asked != "" && (job.Author == nil || *author != *job.Author || asked != job.asked()) {
		if why := s.host.Refuses(ctx, cfg, asked, *author); why != "" {
			return outcome{status: statusError, failure: strings.TrimSpace(why), kind: failBlocked}, ""
		}
	}
	if cfg.GetBool(cronconfig.Preflight) {
		if problem := s.preflight(ctx, cfg, job); problem != "" {
			return outcome{status: statusError, failure: problem, kind: failBlocked}, ""
		}
	}
	script, broken := "", ""
	if job.Script != "" {
		output, err := s.runScript(ctx, cfg, job, job.Script)
		switch {
		case err != nil && job.NoAgent:
			failed := outcome{status: statusError, failure: strings.TrimSpace(strs.Full(err.Error()) + "\n\n" + output)}
			if errors.Is(err, errScriptTimeout) {
				failed.kind = failScript
			}
			return failed, ""
		case err != nil:
			// An agent job still runs when its script fails, told to report the failure, so its prompt can say what to do then.
			broken = strings.TrimSpace(strs.Full(err.Error()) + "\n\n" + output)
		case job.Triage != nil:
			// Keep only the items that matter under the job's rule. Nothing kept means a quiet run.
			if output, err = s.TriageItems(ctx, cfg, output, *job.Triage); err != nil {
				return outcome{status: statusError, failure: strs.Full(err.Error())}, ""
			}
			if strings.TrimSpace(output) == "" {
				if job.NoAgent {
					return outcome{status: statusSilent, silent: true}, ""
				}
				return outcome{status: statusNoWake, silent: true}, ""
			}
		}
		if err == nil && job.NoAgent {
			if strings.TrimSpace(output) == "" || runner.IsSilent(output) {
				return outcome{status: statusSilent, silent: true}, ""
			}
			return outcome{status: statusOK, answer: output}, ""
		}
		// A script that printed nothing, or asked not to wake the agent, leaves nothing to report, so no model is used.
		if err == nil && (strings.TrimSpace(output) == "" || asleep(output)) {
			return outcome{status: statusNoWake, silent: true}, ""
		}
		if err == nil {
			script = output
		}
	}
	monitor := ""
	if job.MonitorScript != "" || job.MonitorURL != "" {
		block, changed, err := s.monitor(ctx, cfg, store, job)
		if err != nil {
			return outcome{status: statusError, failure: strs.Full(err.Error())}, ""
		}
		if !changed {
			return outcome{status: statusNoWake, silent: true}, ""
		}
		monitor = block
	}
	assembled, injected := store.prompt(ctx, job, jobs, script, broken, monitor, s.unseen(cfg, job), runTime(time.Now(),
		jobZone(job, zone(cfg))))
	skilled := len(job.Skills) > 0
	if skilled || injected {
		var problem string
		// Strictly scan user-authored prompt text when only data (not skills) was injected.
		if assembled, problem = scanAssembled(assembled); problem == "" && !skilled {
			problem = scanPrompt(userPrompt(job))
		}
		if problem != "" {
			return outcome{status: statusError, failure: problem}, ""
		}
	} else if problem := scanPrompt(assembled); problem != "" {
		return outcome{status: statusError, failure: problem}, ""
	}
	return outcome{}, assembled
}

// NoConnections, listed among a job's toolsets, keeps the toolsets of connected servers out of its runs. Without it a job limited to some
// toolsets still gets the tools of the MCP servers the profile enables.
const NoConnections = "no_mcp"

// bounded returns the tools a run acting for a chat user may use: the ones the run would get anyway, from the job's own toolsets when
// restricted or else from the jobs surface, that the chat app whose tool surface is place also gives that user. A job never does more
// than the chat user it acts for could in that chat.
func (s *Scheduler) bounded(cfg *config.Config, place string, toolsets []string, restricted bool) []string {
	allowed := s.tools.Select(cfg, place).Tools
	have := s.tools.Select(cfg, Source).Tools
	if restricted {
		have, _ = s.tools.Resolve(cfg, toolsets)
	}
	out := make([]string, 0, len(have))
	for name := range have {
		if _, ok := allowed[name]; ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// held returns the toolsets a run of a job limited to toolsets may use: the job's own list plus the toolset of every connected server,
// such as an MCP server the profile enables, so a list of built-in toolsets does not silently drop them. An empty list allows no
// toolsets at all, NoConnections in the list keeps connected servers out, and a list that names a connected server already chooses
// among them.
func (s *Scheduler) held(cfg *config.Config, toolsets []string) []string {
	out := make([]string, 0, len(toolsets))
	for _, name := range toolsets {
		if name = strings.TrimSpace(name); name != "" && name != NoConnections && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if len(toolsets) == 0 || slices.ContainsFunc(toolsets, func(name string) bool { return strings.TrimSpace(name) == NoConnections }) {
		return out
	}
	sets := s.tools.Sets(cfg)
	for _, name := range out {
		if set, ok := sets.Find(name); ok && set.Connected {
			return out
		}
	}
	for _, set := range sets.List() {
		if set.Connected && !set.Off && !slices.Contains(out, set.Name) {
			out = append(out, set.Name)
		}
	}
	return out
}

// preflight refuses a run before anything is sent to a model when the job is misconfigured: a pinned provider the profile no longer
// configures, missing or unready skills, unavailable toolsets, or an unknown delivery target. Every check fails open: only a definite
// misconfiguration blocks.
func (s *Scheduler) preflight(ctx context.Context, cfg *config.Config, job *Job) string {
	// A pinned job has no fallback models, so a provider the profile no longer configures can only fail.
	if job.Provider != "" && pausing.Pinned(job.Provider, job.Model) && !s.PinnedHere(cfg, job) {
		return fmt.Sprintf("Job is pinned to provider %s, which this profile no longer configures, so its run would fail. Configure %s "+
			"in /settings, or pin a working provider with /cron edit %s provider=<name>.", job.Provider, job.Provider, job.ID)
	}
	// A job with no provider of its own runs on the jobs default provider when it pins nothing, else on the main one. A job pinned to a
	// model has no fallback models, and an unpinned one may have none: then a provider the profile does not configure can only fail.
	if pinned := pausing.Pinned(job.Provider, job.Model); strings.TrimSpace(job.Provider) == "" && s.pins.providers != nil &&
		(pinned || s.host.Fallbacks(cfg) == 0) {
		name := ""
		if !pinned {
			name = cfg.GetString(cronconfig.Provider)
		}
		if name == "" {
			name, _ = s.mainModel(cfg)
		}
		if _, ok := s.pins.providers.Instance(cfg, name); name != "" && !ok {
			rescue := "no fallback model is set up"
			if pinned {
				rescue = "a job pinned to a model does not fall back to other models"
			}
			return fmt.Sprintf("Job runs on provider %s, which this profile does not configure, and %s, so its run would fail. Configure %s "+
				"in /settings, or pin a working provider with /cron edit %s provider=<name>.", name, rescue, name, job.ID)
		}
	}
	if problem := s.unready(ctx, cfg, job); problem != "" {
		return problem
	}
	// A result that cannot be delivered anywhere is a wasted run. A failure-only target is reported by the failed delivery instead.
	if err := s.host.Check(cfg, job.Deliver); err != nil {
		return "Delivery target of the job: " + strs.Full(err.Error())
	}
	if job.FailureDeliver != "" {
		if err := s.host.Check(cfg, job.FailureDeliver); err != nil {
			log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Err(err).Msg("Failure delivery target of the job does not resolve")
		}
	}
	if len(job.Skills) > 0 {
		have := map[string]bool{}
		scope := s.skills.Scope(cfg, fsx.ExpandHome(job.Workdir))
		scope.Platform = Source
		for _, entry := range scope.Loadable(false) {
			have[strings.ToLower(entry.Name)] = true
			if entry.Load != "" {
				have[strings.ToLower(entry.Load)] = true
			}
		}
		var missing []string
		for _, name := range job.Skills {
			if !have[strings.ToLower(strings.TrimSpace(name))] {
				missing = append(missing, name)
			}
		}
		if len(missing) == 1 {
			return fmt.Sprintf("Job requires skill %s, which is not available in this profile. Install it or remove it from the job.", missing[0])
		}
		if len(missing) > 1 {
			return fmt.Sprintf("Job requires skills %s, which are not available in this profile. Install them or remove them from the job.", strs.And(missing))
		}
	}
	if job.EnabledToolsets != nil {
		sets := s.tools.Sets(cfg)
		var missing, empty []string
		for _, toolset := range *job.EnabledToolsets {
			switch set, found := sets.Find(strings.TrimSpace(toolset)); {
			case strings.TrimSpace(toolset) == NoConnections:
			case !sets.Known(toolset):
				missing = append(missing, toolset)
			case found && len(set.Tools) == 0:
				empty = append(empty, toolset)
			}
		}
		if len(missing) > 0 {
			return fmt.Sprintf("Job is restricted to unavailable toolsets: %s. Update its toolsets.", strs.And(missing))
		}
		// A toolset with no tools is usually an MCP server that has not connected for this profile. The check runs before every run,
		// so the job resumes on its own once the server connects.
		if len(empty) > 0 {
			return fmt.Sprintf("Toolsets %s named by this job have no tools for this profile right now: an MCP server that has not "+
				"connected, or one connected only for another profile. If a server is only unreachable for a while, this clears by "+
				"itself once it connects. If a name is wrong, fix the toolset or remove it from the job.", strs.And(empty))
		}
	}
	return ""
}

// unready returns why one of the job's skills cannot be used yet: it needs environment variables, commands, or credential files the
// profile lacks. A skill that does not load is left to the missing-skill check and the prompt.
func (s *Scheduler) unready(ctx context.Context, cfg *config.Config, job *Job) string {
	if len(job.Skills) == 0 {
		return ""
	}
	scope := s.skills.Scope(cfg, fsx.ExpandHome(job.Workdir))
	scope.Platform = Source
	for _, name := range job.Skills {
		view := scope.View(ctx, strings.TrimSpace(name), "", false)
		if ok, _ := view["success"].(bool); !ok || view["readiness_status"] != skills.SetupNeeded {
			continue
		}
		var missing []string
		for key, label := range map[string]string{"missing_required_environment_variables": "environment variable ",
			"missing_required_commands": "command ", "missing_credential_files": "credential file "} {
			for _, item := range listed(view[key]) {
				missing = append(missing, label+item)
			}
		}
		slices.Sort(missing)
		detail := "its required setup"
		if len(missing) > 0 {
			detail = strs.And(missing)
		}
		return fmt.Sprintf("Attached skill %s is not ready: it is missing %s. Provide what it needs, or remove the skill from the job.",
			name, detail)
	}
	return ""
}

// listed reads a list of names from a skill view value.
func listed(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

// deliver dispatches the job output or failure alert to the configured delivery targets. settled, when set, is called once with the
// delivery problems and whether a target other than local received the result, or right away when nothing is delivered.
func (s *Scheduler) deliver(cfg *config.Config, ran *runner.Run, job *Job, result outcome, incident *incidents.Incident, notice bool,
	settled func(problems string, reached bool)) {
	if settled == nil {
		settled = func(string, bool) {}
	}
	addresses := cmp.Or(job.Deliver, runner.Local)
	wrap := cfg.GetBool(cronconfig.Wrap)
	if job.Wrap != nil {
		wrap = *job.Wrap
	}
	delivery := runner.Delivery{Title: job.Title(), Source: Source, Origin: job.ID, Session: result.session, Bare: !wrap}
	if job.Mirror != nil {
		mirror := *job.Mirror
		delivery.Mirror = &mirror
	}
	if job.Origin != nil {
		delivery.From = job.Origin.Session
	}
	switch {
	case result.status == statusOK && !result.silent:
		delivery.Text = result.answer
	case result.status == statusError && !notice:
		// Skip alert if this incident was already alerted or acknowledged.
		log.Info().Str("job", job.ID).Msg("Skipping a duplicate scheduled job failure alert, since its incident was alerted or acknowledged")
		s.host.Unsent(ran, runner.OutcomeWithheld)
		settled("", false)
		return
	case result.status == statusError:
		// Failures of a job that keeps its results local go to icebath's notices.
		addresses = failureAddresses(job)
		delivery.Failure = true
		delivery.Text = s.failureNotice(cfg, job, result, ran)
		if result.more != "" {
			delivery.Text += "\n\n" + result.more
		}
		if job.Schedule.Recurring() {
			if nudge := incidents.Nudge(job.FailureStreak+1, cfg.GetInt(cronconfig.Nudge)); nudge != "" {
				delivery.Text += "\n\n" + nudge
			}
		}
		if incident != nil {
			delivery.Text += "\n\nIncident " + incident.ID + ": failures are reported once, then every " +
				strs.Span(cfg.GetDuration(cronconfig.RepeatAlert)) + " while they continue. Run /cron ack " + incident.ID + " to stop these alerts."
		}
	default:
		// A run with nothing to say records that it was silent, so the delivery history tells it from a lost result.
		if result.silent || result.status == statusOK || result.status == statusSilent || result.status == statusNoWake {
			s.host.Unsent(ran, runner.OutcomeSilent)
		}
		settled("", false)
		return
	}
	// Redact outgoing delivery text and title once before dispatching.
	delivery.Title = redact.Egress(cfg.Profile(), delivery.Title, false, false)
	delivery.Text = redact.Egress(cfg.Profile(), delivery.Text, false, false)
	delivery.Masked = true
	if result.session == "" && inboxes(addresses) {
		// A run that ended without a session has nothing to file, so its notice goes to the chat that created the job.
		addresses = s.unfiled(job, addresses)
	}
	s.host.Send(ran, cfg, addresses, delivery, func(sent []runner.Sending) {
		problems, reached := runner.Problems(sent), false
		for _, sending := range sent {
			reached = reached || sending.Delivered
		}
		defer settled(problems, reached)
		if len(sent) == 0 {
			// Only the saved output holds this result.
			s.host.Unsent(ran, runner.OutcomeLocal)
		}
		if !delivery.Failure {
			s.settleResult(cfg, ran, job, result, sent)
		}
		if problems == "" {
			// Record alert timestamp once delivery succeeds.
			if incident != nil {
				s.alerted(cfg, job, incident.ID)
			}
			return
		}
		if _, err := storeOf(cfg).Update(context.Background(), job.ID, func(stored *Job) error {
			stored.LastDeliveryError = keptError(cfg, problems)
			return nil
		}); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save job delivery error")
		} else {
			s.raise(cfg, job.ID)
		}
	})
}

// Jobs returns public summaries of all jobs in cfg.
func (s *Scheduler) Jobs(_ context.Context, cfg *config.Config) ([]runner.Job, error) {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	out := make([]runner.Job, len(jobs))
	for i, job := range jobs {
		out[i] = public(job)
	}
	return out, nil
}

func (s *Scheduler) Job(_ context.Context, cfg *config.Config, ref string) (runner.Job, error) {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return runner.Job{}, err
	}
	job, err := Find(jobs, ref)
	if err != nil {
		return runner.Job{}, err
	}
	return public(job), nil
}

// public converts an internal Job to a runner.Job summary.
func public(job *Job) runner.Job {
	out := runner.Job{ID: job.ID, Name: job.Title(), Schedule: job.Schedule.Display, Skills: slices.Clone(job.Skills), Kind: job.Schedule.Kind,
		Zone: job.Timezone, Next: job.NextRunAt, On: job.Runnable()}
	switch job.Schedule.Kind {
	case KindCron:
		// Resolve H offsets using the job ID so external schedulers match local timing.
		out.Expr = crontab.Hashed(job.Schedule.Expr, job.ID)
	case KindInterval:
		out.Expr = job.Schedule.Every.String()
	case KindOnce:
		out.Expr = job.Schedule.RunAt.Format(time.RFC3339)
	}
	return out
}

var errRunning = errors.New("Job is already running. Wait for the current run to finish.")

// Fire immediately triggers an extra run of job ref in the background with optional one-time prompt context, or queues it and returns
// Queued while the job is running.
func (s *Scheduler) Fire(ctx context.Context, cfg *config.Config, ref, extra string) error {
	job, err := s.Job(ctx, cfg, ref)
	if err != nil {
		return err
	}
	// Strictly scan manual context before starting the run.
	if problem := scanPrompt(extra); problem != "" {
		return errors.New(problem)
	}
	return s.manualRun(ctx, cfg, job.ID, fire{extra: extra}, "")
}

// Event triggers an extra run of job ref for an external event like Fire. Unsafe event payloads fail during the run so the error is
// recorded.
func (s *Scheduler) Event(ctx context.Context, cfg *config.Config, ref, event, key string) error {
	job, err := s.Job(ctx, cfg, ref)
	if err != nil {
		return err
	}
	f := fire{extra: event}
	if key != "" {
		f.keys = []string{key}
	}
	// A queued event run is accepted like a started one: it runs once the job's current run ends.
	if err := s.manualRun(ctx, cfg, job.ID, f, ""); !errors.Is(err, Queued) {
		return err
	}
	log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Msg("Event run queued behind the job's current run")
	return nil
}

// Took reports whether an event given to Event with key still waits on the job for the job's current run to end (runner.Scheduler).
// Once its run started, the run's ledger entry carries the key.
func (s *Scheduler) Took(_ context.Context, cfg *config.Config, ref, key string) (bool, error) {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return false, err
	}
	job, err := Find(jobs, ref)
	if err != nil {
		return false, err
	}
	return key != "" && !job.Queued.IsZero() && slices.Contains(job.QueuedKeys, key), nil
}

// FireWaiting runs job ref like Fire and waits for the outcome once the run is booked and its delivery settles. A run that has to queue
// behind the job's current run returns Queued without waiting.
func (s *Scheduler) FireWaiting(ctx context.Context, cfg *config.Config, ref, extra string) (Done, error) {
	job, err := s.Job(ctx, cfg, ref)
	if err != nil {
		return Done{}, err
	}
	if problem := scanPrompt(extra); problem != "" {
		return Done{}, errors.New(problem)
	}
	ended := make(chan Done, 1)
	report := func(_ context.Context, done Done) { ended <- done }
	if err := s.manualRun(ctx, cfg, job.ID, fire{extra: extra, report: report}, ""); err != nil {
		return Done{}, err
	}
	select {
	case done := <-ended:
		return done, nil
	case <-ctx.Done():
		return Done{}, fmt.Errorf("Stopped waiting for the run, which carries on in the background: %w", ctx.Err())
	}
}
