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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	// files lists jobs.json paths observed during the last tick; guarded by s.mu.
	files []string
}

func New(cfg *config.Config, host *runner.Runner, skillset *skills.Registry, toolset *tools.Registry) *Scheduler {
	return &Scheduler{config: cfg, host: host, skills: skillset, tools: toolset, drives: map[string]*drive{}, wake: make(chan struct{}, 1)}
}

func (s *Scheduler) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Job"}}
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
	for _, profile := range profiles {
		cfg := s.config.In(profile)
		clock, _ := s.Clock(cfg)
		if clock.Inside {
			s.drop(profile)
			read = s.due(ctx, cfg, false) && read
			continue
		}
		s.drive(ctx, cfg, clock)
		read = s.due(ctx, cfg, true) && read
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

// due evaluates a profile's jobs, advances next run times atomically, and starts due runs. Returns false if the job store could not be read.
func (s *Scheduler) due(ctx context.Context, cfg *config.Config, outside bool) bool {
	store := storeOf(cfg)
	now := time.Now()
	loc := zone(cfg)
	var fire []*Job
	// Counters for skipped late runs, caught-up late runs, and missed external clock runs.
	skipped, caught, missed := 0, 0, 0
	var lapsed []*Job
	// Skip jobs delayed by active provider rate-limit delays; catch-up runs when the delay expires.
	holds := s.Holds(cfg)
	// Unpause jobs with an elapsed ResumeAt timestamp.
	var resumed []*Job
	// Fast path: skip locking and writing if no job needs updates.
	listed, err := store.Load()
	if err == nil && !slices.ContainsFunc(listed, func(job *Job) bool {
		at := lookAt(cfg, store, holds, job, now, outside)
		return !at.IsZero() && !at.After(now)
	}) {
		return true
	}
	err = store.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		resumed = resumeDue(jobs, now, loc)
		kept := jobs[:0]
		for _, job := range jobs {
			if job.State == Completed && !job.LastRunAt.IsZero() && now.Sub(job.LastRunAt) > cfg.GetDuration(cronconfig.Retention) {
				store.forget(job.ID)
				continue
			}
			kept = append(kept, job)
			if !job.Runnable() || job.NextRunAt.IsZero() || job.NextRunAt.After(now) || store.held(job, now) ||
				holdOf(holds, cfg, job, now) != nil {
				continue
			}
			catchUp := cfg.GetBool(cronconfig.CatchUp)
			if job.CatchUp != nil {
				catchUp = *job.CatchUp
			}
			allowed := grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, loc))
			late := now.Sub(job.NextRunAt) > allowed
			// In external-clock mode, only fire runs that exceeded the misfire grace period.
			if outside && !clocks.Misfired(job.NextRunAt, now, cfg.GetDuration(cronconfig.Misfire), job.Schedule.Recurring()) {
				continue
			}
			job.Fired = job.NextRunAt
			if job.Schedule.Recurring() {
				s.advance(job, now, loc)
			} else {
				job.NextRunAt = time.Time{}
			}
			if outside {
				missed++
				fire = append(fire, job)
				continue
			}
			if late && !catchUp && job.Schedule.Recurring() {
				// Skip recurring runs past grace when catch-up is disabled, and record the miss.
				skipped++
				lapsed = append(lapsed, job)
				continue
			}
			if late {
				caught++
			}
			fire = append(fire, job)
		}
		return kept, nil
	})
	if err != nil {
		s.pulse.failed(cfg.Profile(), err)
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to read scheduled jobs")
		return false
	}
	// Record pulse metrics only after job state updates are persisted.
	for range skipped {
		s.pulse.lateRun(cfg.Profile(), false)
	}
	for _, job := range lapsed {
		if err := s.host.Missed(cfg, Source, job.ID, job.Title(), 1, job.Fired, "Scheduled run missed while inactive; catch-up is disabled for this job."); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("Failed to record missed scheduled run in ledger")
		}
	}
	for range caught {
		s.pulse.lateRun(cfg.Profile(), true)
	}
	for range missed {
		s.pulse.firedHere(cfg.Profile())
	}
	if missed > 0 {
		log.Warn().Str("profile", cfg.Profile()).Int("jobs", missed).
			Msg("External scheduler missed grace for scheduled jobs; firing locally")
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
	for _, job := range fire {
		s.start(cfg, job.ID, "", "")
	}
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

// start acquires the job run lock and executes the job asynchronously, returning false if already running.
func (s *Scheduler) start(cfg *config.Config, id, extra, by string) bool {
	release, free, err := fsx.TryLock(storeOf(cfg).running(id))
	if err != nil || !free {
		return false
	}
	s.host.Go(cfg.Profile(), func(ctx context.Context) {
		// Re-evaluate schedules once the run finishes and releases its lock.
		defer s.poke()
		defer release()
		defer s.unclaim(cfg, id, by)
		if err := s.run(ctx, cfg, id, extra); err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("Scheduled job failed to start")
		}
	})
	return true
}

// outcome stores the result of a single job execution.
type outcome struct {
	status, answer, failure string
	silent                  bool
	session                 string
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
func (s *Scheduler) run(ctx context.Context, cfg *config.Config, id, extra string) error {
	store := storeOf(cfg)
	jobs, err := store.Load()
	if err != nil {
		return err
	}
	job, err := Find(jobs, id)
	if err != nil {
		return err
	}
	if extra != "" {
		job.ManualRunPrompt = strings.TrimSpace(job.ManualRunPrompt + "\n\n" + extra)
	}
	started := time.Now()
	// Early outcome if pre-run checks or scripts short-circuit execution.
	var early outcome
	promptText := ""
	// Resolve model and provider as a pair from the job or fall back to jobs settings.
	model, provider := job.Model, job.Provider
	if model == "" && provider == "" {
		model, provider = cfg.GetString(cronconfig.Model), cfg.GetString(cronconfig.Provider)
	}
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: job.ID, Title: job.Title(), Directory: fsx.ExpandHome(job.Workdir),
		Display: job.Prompt, Model: model, Provider: provider, Effort: job.ReasoningEffort, Skills: job.Skills, Unattended: true, Limit: job.Limit,
		Settings: filesconfig.JobSettings(job.Writable),
		// Use job speed, falling back to jobs settings or normal (never the profile's interactive Speed).
		Speed: Speed(cfg, job),
		// Suppress mid-run deliveries since the final answer is delivered once on completion.
		Promised: job.Deliver,
		// Identify this execution as a scheduled cron run under the cron principal.
		Worker: string(workers.KindCron), Principal: authority.CronPrincipal,
		Prepare: func(ctx context.Context, run *runner.Run) (string, *runner.Reply, error) {
			// Bind the request ID to the job and run ID for ledger tracking.
			run.RequestID = authority.CronRequest(job.ID, run.ID)
			early, promptText = s.prepare(ctx, cfg, store, job, jobs)
			if early.status != "" {
				return "", &runner.Reply{Text: early.answer, Failure: early.failure, Quiet: early.silent}, nil
			}
			return promptText, nil, nil
		}}
	if request.Session = s.session(ctx, cfg, job); request.Session != "" {
		request.WhenIdle = true
	}
	if job.EnabledToolsets != nil {
		request.Toolsets, request.Restricted = *job.EnabledToolsets, true
	}
	// Delegate unreachable retries to the backoff ladder; pinned jobs do not fall back to other models (pins.go).
	request.Rerun = rerun(cfg, job, started)
	request.Pinned = pausing.Pinned(job.Provider, job.Model)
	reaching := outageOf(job)
	ran, err := s.host.Run(ctx, request)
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
	_, err = store.Update(ctx, job.ID, func(stored *Job) error {
		stored.LastRunAt = started
		stored.LastStatus = result.status
		stored.LastError = keptError(cfg, result.failure)
		stored.LastDeliveryError = ""
		stored.ManualRunPrompt = ""
		stored.MonitorState = job.MonitorState
		if stored.Attach && ran != nil && result.session != "" {
			stored.Session = result.session
		}
		switch result.status {
		case statusError:
			stored.FailureStreak++
		case statusBusy:
			return nil
		default:
			stored.FailureStreak = 0
		}
		// Retries on the backoff ladder repeat the original run and do not increment Repeat.Completed.
		if result.status != statusStopped && !reaching.retried {
			stored.Repeat.Completed++
		}
		if (stored.Repeat.Times != nil && stored.Repeat.Completed >= *stored.Repeat.Times) || stored.Schedule.Kind == KindOnce {
			stored.State, stored.NextRunAt = Completed, time.Time{}
		}
		// Update NextRunAt for any pending retry or quota delay; suppress alerts while retries remain pending.
		reaching.plan(cfg, stored, time.Now())
		if stored.Retry != nil {
			notice = false
		}
		if result.status == statusError && notice {
			stored.LastAlertAt = time.Now()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if reaching.parked {
		s.changed(cfg)
	}
	if result.status == statusError {
		result.more = strings.TrimSpace(reaching.said(cfg, job, time.Now()) + "\n\n" + pinnedNote(job, ran))
	}
	if result.status != statusBusy {
		s.pulse.ended(JobEnd{Profile: cfg.Profile(), Job: job.ID, Status: result.status, Failure: result.failure, Started: started,
			Ended: time.Now()})
	}
	s.deliver(cfg, ran, job, result, incident, notice)
	return nil
}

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
func (s *Scheduler) prepare(ctx context.Context, cfg *config.Config, store *Store, job *Job, jobs []*Job) (outcome, string) {
	if cfg.GetBool(cronconfig.Preflight) {
		if problem := s.preflight(cfg, job); problem != "" {
			return outcome{status: statusError, failure: problem}, ""
		}
	}
	script := ""
	if job.Script != "" {
		output, err := s.runScript(ctx, cfg, job, job.Script)
		if err != nil {
			return outcome{status: statusError, failure: strings.TrimSpace(strs.Full(err.Error()) + "\n\n" + output)}, ""
		}
		if job.NoAgent {
			if strings.TrimSpace(output) == "" || runner.IsSilent(output) {
				return outcome{status: statusSilent, silent: true}, ""
			}
			return outcome{status: statusOK, answer: output}, ""
		}
		if asleep(output) {
			return outcome{status: statusNoWake, silent: true}, ""
		}
		script = output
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
	assembled, injected := store.prompt(ctx, job, jobs, script, monitor)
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

// preflight verifies that all required skills and restricted toolsets exist in the profile.
func (s *Scheduler) preflight(cfg *config.Config, job *Job) string {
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
		var missing []string
		for _, toolset := range *job.EnabledToolsets {
			if !sets.Known(toolset) {
				missing = append(missing, toolset)
			}
		}
		if len(missing) > 0 {
			return fmt.Sprintf("Job is restricted to unavailable toolsets: %s. Update its toolsets.", strs.And(missing))
		}
	}
	return ""
}

// deliver dispatches the job output or failure alert to the configured delivery targets.
func (s *Scheduler) deliver(cfg *config.Config, ran *runner.Run, job *Job, result outcome, incident *incidents.Incident, notice bool) {
	addresses := cmp.Or(job.Deliver, runner.Local)
	delivery := runner.Delivery{Title: job.Title(), Source: Source, Origin: job.ID, Session: result.session,
		Bare: !cfg.GetBool(cronconfig.Wrap)}
	switch {
	case result.status == statusOK && !result.silent:
		delivery.Text = result.answer
	case result.status == statusError && !notice:
		// Skip alert if this incident was already alerted or acknowledged.
		log.Info().Str("job", job.ID).Msg("Skipping duplicate scheduled job failure alert; incident already alerted or acknowledged")
		return
	case result.status == statusError:
		addresses = cmp.Or(job.FailureDeliver, addresses)
		delivery.Failure = true
		delivery.Text = strs.Full(result.failure)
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
		return
	}
	// Redact outgoing delivery text and title once before dispatching.
	delivery.Title = redact.Egress(cfg.Profile(), delivery.Title, false, false)
	delivery.Text = redact.Egress(cfg.Profile(), delivery.Text, false, false)
	delivery.Masked = true
	if addresses == runner.Local && delivery.Failure {
		// Route local-only job failures to app notices.
		addresses = "notice"
	}
	s.host.Deliver(ran, cfg, addresses, delivery, func(problems string) {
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

// Fire immediately triggers job ref in the background with optional one-time prompt context.
func (s *Scheduler) Fire(ctx context.Context, cfg *config.Config, ref, extra string) error {
	job, err := s.Job(ctx, cfg, ref)
	if err != nil {
		return err
	}
	// Strictly scan manual context before starting the run.
	if problem := scanPrompt(extra); problem != "" {
		return errors.New(problem)
	}
	if !s.start(cfg, job.ID, extra, "") {
		return errRunning
	}
	return nil
}

// Event immediately triggers job ref for an external event; unsafe event payloads fail during the run so the error is recorded.
func (s *Scheduler) Event(ctx context.Context, cfg *config.Config, ref, event string) error {
	job, err := s.Job(ctx, cfg, ref)
	if err != nil {
		return err
	}
	if !s.start(cfg, job.ID, event, "") {
		return errRunning
	}
	return nil
}
