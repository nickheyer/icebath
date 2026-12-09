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

// Source of the runs of scheduled jobs, which the approval settings of scheduled jobs apply to
const Source = "cron"

// The scheduler: runs the jobs of each profile whose schedules this icebath runs when they are due by the clock its setting picks, its own
// or an outside one, and any job at once when asked. A run of a job holds the job's lock in the profile's folder, so no two icebaths run
// one job at once
type Scheduler struct {
	config *config.Config
	host   *runner.Runner
	skills *skills.Registry
	tools  *tools.Registry
	// How its work went in this process
	pulse pulse
	mu    sync.Mutex
	// Outside clocks deciding for profiles, by profile
	drives map[string]*drive
	// Who hears of the incidents of jobs, and what this process told of them (incidents.go)
	told tellings
	// The hosts a pin of a job's model asks: the main model, and the guards of models (pins.go)
	pins pinning
	// wake takes one signal when a job is made, changed or resumed in this process.
	wake chan struct{}
	// files are the jobs files the last look read, which the runner watches for other icebaths' writes. s.mu guards it.
	files []string
}

func New(cfg *config.Config, host *runner.Runner, skillset *skills.Registry, toolset *tools.Registry) *Scheduler {
	return &Scheduler{config: cfg, host: host, skills: skillset, tools: toolset, drives: map[string]*drive{}, wake: make(chan struct{}, 1)}
}

func (s *Scheduler) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Job"}}
}

// The scheduler as a service of this icebath
func (s *Scheduler) Service() runner.Service {
	return runner.Service{Name: "cron", Title: "Scheduled jobs", About: "Runs due jobs for this icebath's profiles",
		Claims: true}
}

// Start checks for due jobs immediately, then on every configured tick while the service runs (ticker.go), and drives the external clock
// for each profile that uses an external clock. It returns after every external clock it started has ended
func (s *Scheduler) Start(ctx context.Context, _ *runner.Runner) error {
	s.ticking(ctx)
	s.halt()
	return nil
}

// Blueprints of icebath's own catalog, which the screens list with those other registrants offer
func (s *Scheduler) Blueprints(*config.Config) []runner.Blueprint {
	return slices.Clone(catalog)
}

func zone(cfg *config.Config) *time.Location {
	if z, err := cfg.Zone(); err == nil && z != nil {
		return z
	}
	return time.Local
}

// Runs every job that is due of each profile whose schedules this icebath runs, each once. A profile a stop of icebath holds is passed over,
// so its jobs due meanwhile run late or are skipped once the stop is lifted, as each job's catch-up and grace say
//
// The clock the setting of each profile picks decides when its jobs fire: this one, or an outside one driven for the profile, after which
// this tick fires only what the outside clock let pass its grace unfired, as alpha's misfire catch-up does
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

// Lock a run of the job holds, which tells every icebath the job runs now
func (s *Store) running(id string) string { return filepath.Join(s.dir, "running", id+".lock") }

// Whether a run of the job goes on in this icebath or another. A run holds its lock file, which no holder removes, so a job with no lock file
// runs nowhere, and its lock is tried only when the file is there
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

// Takes the jobs of the profile that are due: each moved to its next run before it starts, so a run is never started twice. false when the
// jobs could not be read. With an outside clock deciding for the profile, only the jobs it let pass the misfire grace unfired are taken, a
// job that runs once only while no more than two minutes late, and each is fired whatever catch-up says, since icebath ran meanwhile
func (s *Scheduler) due(ctx context.Context, cfg *config.Config, outside bool) bool {
	store := storeOf(cfg)
	now := time.Now()
	loc := zone(cfg)
	var fire []*Job
	// Runs late skipped as runs missed are not made up, runs late made up, and runs an outside clock never fired. The jobs of those skipped
	skipped, caught, missed := 0, 0, 0
	var lapsed []*Job
	// A job a provider's limit holds is not fired while the hold lasts, its missed time going by its misfire rule once it ends
	holds := s.Holds(cfg)
	// A job paused until a time resumes once its time came, a run missed meanwhile kept due for its misfire rule (pauses.go)
	var resumed []*Job
	// The look reads the kept copy, and the lock and a write come only when some job has to change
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
			// A run an outside clock let pass unfired is fired here as alpha's misfire catch-up says (cron/clocks)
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
				// Too late, and runs missed are not made up: on to the next, the run missed booked in the ledger of runs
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
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Could not read the scheduled jobs")
		return false
	}
	// Runs late are counted once the jobs moved on past them are kept, so a tick that kept nothing counts nothing
	for range skipped {
		s.pulse.lateRun(cfg.Profile(), false)
	}
	for _, job := range lapsed {
		if err := s.host.Missed(cfg, Source, job.ID, job.Title(), 1, job.Fired, "It was due while no icebath ran it, and the job does "+
			"not catch up a run it missed."); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("A scheduled job's missed run could not be recorded in the run ledger")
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
			Msg("Scheduled jobs the outside scheduler never fired passed their grace, so this icebath fired them")
	}
	for _, job := range resumed {
		log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Msg("A paused job resumed at its time")
		if err := s.register(ctx, cfg, job); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("A job that resumed could not be registered with the outside scheduler")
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

// Moves the job to its next run after now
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

// Runs the job in the background under its lock, the context given for this run alone, and lets go of the claim of the fire the holder
// named once the run ended. false when it runs already here or in another icebath
func (s *Scheduler) start(cfg *config.Config, id, extra, by string) bool {
	release, free, err := fsx.TryLock(storeOf(cfg).running(id))
	if err != nil || !free {
		return false
	}
	s.host.Go(cfg.Profile(), func(ctx context.Context) {
		// The run may finish, retry or reschedule the job, so the scheduler looks again after the run releases it
		defer s.poke()
		defer release()
		defer s.unclaim(cfg, id, by)
		if err := s.run(ctx, cfg, id, extra); err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("A scheduled job did not run")
		}
	})
	return true
}

// What one run of a job came to
type outcome struct {
	status, answer, failure string
	silent                  bool
	session                 string
	// What the failure's notice says beside it of the job's ladder and its provider's hold (outages.go)
	more string
}

// Statuses of a run
const (
	statusOK      = "ok"
	statusError   = "error"
	statusSilent  = "silent"
	statusNoWake  = "no_change"
	statusStopped = "stopped"
	// The job's own session had a reply going, so the run waits for the next one
	statusBusy = "busy"
)

// The session the job's runs go on in when it keeps one: the one of its last run while it is there and of the job's profile, none for a
// new one, so a job a distribution or a copy brought along never goes on in a session of another profile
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

// The speed the job's runs ask of their provider: the job's own, otherwise Speed of the jobs settings, normal where neither names one
func Speed(cfg *config.Config, job *Job) string {
	return cmp.Or(job.Speed, strings.TrimSpace(cfg.GetString(cronconfig.Speed)), provider.SpeedNormal)
}

// One run of the job through the runner: its script, its monitor, then the agent, then what came of it recorded and delivered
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
	// What the steps before the agent came to, empty when the agent was sent the prompt
	var early outcome
	promptText := ""
	// The model and its provider come as a pair, the job's when it names either, otherwise those the settings give jobs
	model, provider := job.Model, job.Provider
	if model == "" && provider == "" {
		model, provider = cfg.GetString(cronconfig.Model), cfg.GetString(cronconfig.Provider)
	}
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: job.ID, Title: job.Title(), Directory: fsx.ExpandHome(job.Workdir),
		Display: job.Prompt, Model: model, Provider: provider, Effort: job.ReasoningEffort, Skills: job.Skills, Unattended: true, Limit: job.Limit,
		Settings: filesconfig.JobSettings(job.Writable),
		// The job's own speed, otherwise the one the settings give jobs, normal unless a person chose another: never the profile's Speed
		Speed: Speed(cfg, job),
		// The answer is delivered once the run ends, so a message the agent sends to the same place on the way would say it twice
		Promised: job.Deliver,
		// The run's turn is a cron execution, and its message is admitted for the scheduler, whichever icebath or person fired the job
		Worker: string(workers.KindCron), Principal: authority.CronPrincipal,
		Prepare: func(ctx context.Context, run *runner.Run) (string, *runner.Reply, error) {
			// The message is admitted under the request id that names the job and this run, the id its attempts have in the ledger of runs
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
	// A provider out of reach is waited out by the job's ladder rather than inside the run, while the ladder would take the run again; a
	// job that names its own model is held to it, walking no fallback models (pins.go)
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
			log.Warn().Str("job", job.ID).Err(err).Msg("Could not keep the output of a scheduled job")
		}
		output = kept
	}
	// A failure opens or adds to the incident of its kind, told once and again only after the gap. A run that went well resolves them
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
		// The run again of a rung is the run it repeats, so it does not count as one of the job's runs
		if result.status != statusStopped && !reaching.retried {
			stored.Repeat.Completed++
		}
		if (stored.Repeat.Times != nil && stored.Repeat.Completed >= *stored.Repeat.Times) || stored.Schedule.Kind == KindOnce {
			stored.State, stored.NextRunAt = Completed, time.Time{}
		}
		// The ladder and a run made up after a hold set the next run apart from the schedule. A failure a rung runs again is not told yet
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

// What a reply of the agent came to for the job
func judged(reply runner.Reply) outcome {
	result := outcome{session: reply.Session, answer: reply.Text}
	first, rest, _ := strings.Cut(strings.TrimSpace(reply.Text), "\n")
	switch {
	case reply.Stopped && reply.Failure != "" && !reply.Waiting:
		result.status, result.failure = statusStopped, reply.Failure
	case reply.Failure != "":
		result.status, result.failure = statusError, reply.Failure
	case strings.TrimSpace(first) == Failure:
		result.status, result.failure, result.answer = statusError, cmp.Or(strings.TrimSpace(rest), "The run said it failed."), ""
	case reply.Quiet || runner.IsSilent(reply.Text):
		result.status, result.silent = statusSilent, true
	case strings.TrimSpace(reply.Text) == "":
		result.status, result.failure = statusError, "The agent ended its reply without an answer."
	default:
		result.status = statusOK
	}
	return result
}

// Runs the job's checks, script and monitor, what came of them when the agent is not to be sent anything, and otherwise the prompt the
// agent is given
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
		// What the user gave the run gets the strict scan too where data alone, no skill, joined it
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

// What the job needs that the profile lacks, the skills it loads on the surface its runs are shown on and the toolsets it is held to; empty
// when it has all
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
			return fmt.Sprintf("The job loads %s, which this profile does not have. Install it, or take it out of the job.", missing[0])
		}
		if len(missing) > 1 {
			return fmt.Sprintf("The job loads %s, which this profile does not have. Install them, or take them out of the job.", strs.And(missing))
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
			return fmt.Sprintf("The job is held to toolsets there are none of here: %s. Change its toolsets.", strs.And(missing))
		}
	}
	return ""
}

// Delivers the answer, or the failure, where the job says, through the runner so a place that failed is tried again. What stays
// undelivered once no try is to come is kept with the job
func (s *Scheduler) deliver(cfg *config.Config, ran *runner.Run, job *Job, result outcome, incident *incidents.Incident, notice bool) {
	addresses := cmp.Or(job.Deliver, runner.Local)
	delivery := runner.Delivery{Title: job.Title(), Source: Source, Origin: job.ID, Session: result.session,
		Bare: !cfg.GetBool(cronconfig.Wrap)}
	switch {
	case result.status == statusOK && !result.silent:
		delivery.Text = result.answer
	case result.status == statusError && !notice:
		// The incident of this failure was told already, or a user acknowledged it
		log.Info().Str("job", job.ID).Msg("A scheduled job failure is not reported again because its incident was already reported or acknowledged")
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
			delivery.Text += "\n\nIncident " + incident.ID + ": its failures are reported once, then again every " +
				strs.Span(cfg.GetDuration(cronconfig.RepeatAlert)) + " while they continue. /cron ack " + incident.ID + " stops the reports."
		}
	default:
		return
	}
	// What leaves for a chat, a room or any other place is masked once here whatever the profile says, the job's name too
	delivery.Title = redact.Egress(cfg.Profile(), delivery.Title, false, false)
	delivery.Text = redact.Egress(cfg.Profile(), delivery.Text, false, false)
	delivery.Masked = true
	if addresses == runner.Local && delivery.Failure {
		// A failure of a job that delivers nowhere is still told in the app
		addresses = "notice"
	}
	s.host.Deliver(ran, cfg, addresses, delivery, func(problems string) {
		if problems == "" {
			// The incident counts as told once its notice went out
			if incident != nil {
				s.alerted(cfg, job, incident.ID)
			}
			return
		}
		if _, err := storeOf(cfg).Update(context.Background(), job.ID, func(stored *Job) error {
			stored.LastDeliveryError = keptError(cfg, problems)
			return nil
		}); err != nil {
			log.Warn().Str("job", job.ID).Err(err).Msg("Could not keep why a scheduled job's result was not delivered")
		}
	})
}

// Jobs of the profile, as other features see them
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

// The job as other features see it
func public(job *Job) runner.Job {
	out := runner.Job{ID: job.ID, Name: job.Title(), Schedule: job.Schedule.Display, Skills: slices.Clone(job.Skills), Kind: job.Schedule.Kind,
		Zone: job.Timezone, Next: job.NextRunAt, On: job.Runnable()}
	switch job.Schedule.Kind {
	case KindCron:
		// H worked out from the job's id, so a scheduler elsewhere fires what this one would
		out.Expr = crontab.Hashed(job.Schedule.Expr, job.ID)
	case KindInterval:
		out.Expr = job.Schedule.Every.String()
	case KindOnce:
		out.Expr = job.Schedule.RunAt.Format(time.RFC3339)
	}
	return out
}

var errRunning = errors.New("That job is running already. It runs again once this run ended.")

// Runs the job now in the background, what fired it given to the agent for this run alone
func (s *Scheduler) Fire(ctx context.Context, cfg *config.Config, ref, extra string) error {
	job, err := s.Job(ctx, cfg, ref)
	if err != nil {
		return err
	}
	// The context given for this run alone is the user's text, refused before the run starts when the strict scan of a prompt flags it
	if problem := scanPrompt(extra); problem != "" {
		return errors.New(problem)
	}
	if !s.start(cfg, job.ID, extra, "") {
		return errRunning
	}
	return nil
}

// Runs the job now in the background for an outside event, such as a webhook's, what the event says given to the agent for this run
// alone. The event is not refused here: a run whose event the strict scan of a prompt flags fails, and the failure is kept with the job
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
