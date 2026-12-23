package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Spec describes job fields to create or update. Nil fields remain unchanged during edits.
type Spec struct {
	Name, Prompt, Schedule    *string
	Skills                    *[]string
	Model, Provider, Effort   *string
	Script, Interpreter       *string
	NoAgent                   *bool
	MonitorScript, MonitorURL *string
	ContextFrom               *[]string
	Repeat                    *int
	Deliver, FailureDeliver   *string
	// Toolsets restricts runs to the listed toolsets (an empty list disables all of them), and Unrestricted clears a restriction so runs
	// use the default toolsets again. Unrestricted wins when both are set.
	Toolsets          *[]string
	Unrestricted      bool
	Workdir, Timezone *string
	Grace, Limit      *time.Duration
	// CatchUp controls missed-run handling ("run", "skip", or empty to use the profile default).
	CatchUp *string
	Attach  *bool
	Origin  *runner.Origin
	// FromSuggestion records the suggestion or blueprint ID that created the job.
	FromSuggestion string
	// Paused and PausedReason set or clear the paused state when creating or editing a job.
	Paused       *bool
	PausedReason *string
	// Pinned locks the job to the current main model unless an explicit model is also specified.
	Pinned *bool
	// Speed sets the provider tier (normal, slow, fast, ultrafast), or empty to use the jobs default.
	Speed *string
	// Writable lists directories job runs may modify without confirmation, in addition to the session directory.
	Writable *[]string
	// Wrap overrides the jobs heading setting: "on", "off", or "inherit" (or empty) to follow the setting.
	Wrap *string
	// Mirror overrides whether receiving chats also get results in their conversation: "on", "off", or "inherit" (or empty).
	Mirror *string
	// Triage sets the scoring stage for the script output. A Triage with empty Criteria clears it.
	Triage *Triage
	// Author is the chat user saving the job from the chat app whose tool surface is Place, or nil for the local user or a client. A save
	// by a chat user binds the job to that user's limits there (Job.Author), and a save without one keeps the limits the job has.
	Author *tools.Author
	Place  string
	// Asked is the session of the chat that decides whether Author may still start runs, or "" for the session in Origin.
	Asked string
}

// maxJobs is the maximum number of scheduled jobs per profile.
const maxJobs = 200

// Create validates spec, persists a new scheduled job, and registers it with any active external clock.
func (s *Scheduler) Create(ctx context.Context, cfg *config.Config, spec Spec) (*Job, error) {
	if spec.Schedule == nil || strings.TrimSpace(*spec.Schedule) == "" {
		return nil, errors.New("Schedule is required. " + ScheduleHelp)
	}
	job := &Job{ID: strs.Random(12), Enabled: true, State: Scheduled, CreatedAt: time.Now(), Deliver: runner.FromOrigin,
		FromSuggestion: spec.FromSuggestion}
	if err := s.apply(cfg, job, spec, true); err != nil {
		return nil, err
	}
	// Apply initial paused state and default reason if requested.
	reason, err := pausing.Created(spec.Paused != nil && *spec.Paused, strs.Deref(spec.PausedReason))
	if err != nil {
		return nil, err
	}
	if reason != "" {
		job.Enabled, job.State, job.PausedAt, job.PausedReason, job.NextRunAt = false, Paused, time.Now(), reason, time.Time{}
	}
	if err := s.guard(ctx, cfg, job.Provider, job.Model); err != nil {
		return nil, err
	}
	err = storeOf(cfg).Change(ctx, func(jobs []*Job) ([]*Job, error) {
		if len(jobs) >= maxJobs {
			return nil, fmt.Errorf("Profile has reached the limit of %d jobs. Remove existing jobs first.", maxJobs)
		}
		if job.Name != "" && slices.ContainsFunc(jobs, func(j *Job) bool { return strings.EqualFold(j.Name, job.Name) }) {
			return nil, fmt.Errorf("A job named %q already exists. Choose a different name.", job.Name)
		}
		return append(jobs, job), nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(cfg)
	// Save the job before registering with the external clock so registration failures do not discard it.
	return job, s.register(ctx, cfg, job)
}

// Edit updates an existing job matching ref and re-registers it with any active external clock.
func (s *Scheduler) Edit(ctx context.Context, cfg *config.Config, ref string, spec Spec) (*Job, error) {
	// Validate model guards before acquiring the job store lock since guards may query pricing.
	if spec.Pinned != nil || spec.Model != nil || spec.Provider != nil {
		if jobs, err := storeOf(cfg).Load(); err == nil {
			if found, err := Find(jobs, ref); err == nil {
				preview := found.clone()
				if s.apply(cfg, preview, spec, false) == nil && (preview.Model != found.Model || preview.Provider != found.Provider) {
					if err := s.guard(ctx, cfg, preview.Provider, preview.Model); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	var out *Job
	err := storeOf(cfg).Change(ctx, func(jobs []*Job) ([]*Job, error) {
		job, err := Find(jobs, ref)
		if err != nil {
			return nil, err
		}
		changed := *job
		if err := s.apply(cfg, &changed, spec, false); err != nil {
			return nil, err
		}
		if err := steered(ctx, job, repurposed(job, &changed)); err != nil {
			return nil, err
		}
		if changed.Name != "" && !strings.EqualFold(changed.Name, job.Name) &&
			slices.ContainsFunc(jobs, func(j *Job) bool { return j != job && strings.EqualFold(j.Name, changed.Name) }) {
			return nil, fmt.Errorf("A job named %q already exists.", changed.Name)
		}
		// Apply pause or resume atomically with the edit so validation failures roll back everything.
		if spec.Paused != nil && *spec.Paused == changed.Enabled {
			now := time.Now()
			switch {
			case *spec.Paused:
				err = pause(&changed, trimmed(spec.PausedReason), time.Time{}, now)
			case changed.State == Completed:
				err = errors.New("Job has completed all scheduled runs. Update its schedule to run it again.")
			default:
				err = resume(&changed, now, zone(cfg), cfg.GetDuration(cronconfig.Grace))
			}
			if err != nil {
				return nil, err
			}
		}
		*job = changed
		out = job.clone()
		return jobs, nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(cfg)
	return out, s.register(ctx, cfg, out)
}

// jobSpeed validates and normalizes a job speed tier name.
func jobSpeed(word string) (string, error) {
	if word == "" {
		return "", nil
	}
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		return "", errors.New("Job speed must be normal, slow, fast, or ultrafast.")
	}
	return provider.TierWord(tier), nil
}

func trimmed(p *string) string {
	return strings.TrimSpace(strs.Deref(p))
}

// apply copies non-nil spec fields onto job and validates the resulting configuration.
func (s *Scheduler) apply(cfg *config.Config, job *Job, spec Spec, creating bool) error {
	if spec.Name != nil {
		job.Name = trimmed(spec.Name)
	}
	if spec.Prompt != nil {
		prompt := trimmed(spec.Prompt)
		if problem := Scan(prompt); problem != "" {
			return errors.New(problem)
		}
		job.Prompt = prompt
	}
	if spec.Skills != nil {
		job.Skills = strs.Unique(strs.List(*spec.Skills))
	}
	if spec.Writable != nil {
		folders, err := toolsconfig.JobFolders(*spec.Writable)
		if err != nil {
			return err
		}
		job.Writable = folders
	}
	if spec.Model != nil {
		job.Model = trimmed(spec.Model)
	}
	if spec.Provider != nil {
		job.Provider = trimmed(spec.Provider)
	}
	if spec.Pinned != nil {
		mainProvider, mainModel := s.mainModel(cfg)
		provider, model, err := pausing.Pin(*spec.Pinned, spec.Model != nil || spec.Provider != nil, job.Provider, job.Model, mainProvider,
			mainModel)
		if err != nil {
			return err
		}
		job.Provider, job.Model = provider, model
	}
	if spec.Effort != nil {
		job.ReasoningEffort = trimmed(spec.Effort)
	}
	if spec.Speed != nil {
		speed, err := jobSpeed(trimmed(spec.Speed))
		if err != nil {
			return err
		}
		job.Speed = speed
	}
	if spec.Script != nil {
		job.Script = trimmed(spec.Script)
	}
	if spec.Interpreter != nil {
		job.Interpreter = trimmed(spec.Interpreter)
	}
	if spec.NoAgent != nil {
		job.NoAgent = *spec.NoAgent
	}
	if spec.MonitorScript != nil {
		job.MonitorScript = trimmed(spec.MonitorScript)
	}
	if spec.MonitorURL != nil {
		job.MonitorURL = trimmed(spec.MonitorURL)
		job.MonitorState = nil
	}
	if spec.ContextFrom != nil {
		job.ContextFrom = strs.Unique(strs.List(*spec.ContextFrom))
	}
	switch {
	case spec.Unrestricted:
		job.EnabledToolsets = nil
	case spec.Toolsets != nil:
		toolsets := strs.Unique(strs.List(*spec.Toolsets))
		job.EnabledToolsets = &toolsets
	}
	if spec.Workdir != nil {
		job.Workdir = trimmed(spec.Workdir)
	}
	if spec.Timezone != nil {
		job.Timezone = trimmed(spec.Timezone)
		if job.Timezone != "" {
			if _, err := time.LoadLocation(job.Timezone); err != nil {
				return fmt.Errorf("Unknown timezone %q. Use an IANA name such as America/New_York.", job.Timezone)
			}
		}
	}
	if spec.Grace != nil {
		job.Grace = max(*spec.Grace, 0)
	}
	if spec.Limit != nil {
		job.Limit = max(*spec.Limit, 0)
		if job.Limit > 0 && job.Limit < time.Minute {
			return errors.New("Run limit must be at least 1m (or empty for unlimited).")
		}
	}
	if spec.CatchUp != nil {
		switch word := strings.ToLower(trimmed(spec.CatchUp)); word {
		case "":
			job.CatchUp = nil
		case CatchUpRun, CatchUpSkip:
			catchUp := word == CatchUpRun
			job.CatchUp = &catchUp
		default:
			return fmt.Errorf("Invalid catch-up value %q: must be run, skip, or empty to use the profile default.", word)
		}
	}
	if spec.Attach != nil {
		job.Attach = *spec.Attach
		if !job.Attach {
			job.Session = ""
		}
	}
	if spec.Origin != nil {
		job.Origin = spec.Origin
	}
	if spec.Author != nil && spec.Author.ID != "" {
		author := *spec.Author
		job.Author, job.Place, job.Asked = &author, spec.Place, spec.Asked
	}
	origin := runner.Origin{}
	if job.Origin != nil {
		origin = *job.Origin
	}
	// Route origin deliveries to app notices when the job does not have a deliverable origin address.
	nowhere := s.host.Address(origin) == ""
	if nowhere {
		for _, field := range []*string{spec.Deliver, spec.FailureDeliver} {
			if field != nil {
				addresses := runner.Split(*field)
				for i, address := range addresses {
					if address == runner.FromOrigin {
						addresses[i] = noticeTarget
					}
				}
				*field = strings.Join(addresses, ",")
			}
		}
	}
	for _, field := range []struct {
		value *string
		into  *string
	}{{spec.Deliver, &job.Deliver}, {spec.FailureDeliver, &job.FailureDeliver}} {
		if field.value == nil {
			continue
		}
		address := trimmed(field.value)
		if address == "" {
			*field.into = ""
			continue
		}
		if err := s.host.Check(cfg, address); err != nil {
			return err
		}
		resolved, err := s.host.Resolve(address, origin)
		if err != nil {
			return err
		}
		*field.into = resolved
	}
	if job.Deliver == runner.FromOrigin {
		job.Deliver = noticeTarget
		if resolved, err := s.host.Resolve(runner.FromOrigin, origin); err == nil && !nowhere {
			job.Deliver = resolved
		}
	}
	if job.Workdir != "" && !filepath.IsAbs(fsx.ExpandHome(job.Workdir)) {
		return errors.New("Working directory must be an absolute path, such as ~/projects/site.")
	}
	var script, monitor string
	if job.Script != "" {
		argv, err := s.host.Script(cfg, job.Script, job.Interpreter)
		if err != nil {
			return err
		}
		script = argv[len(argv)-1]
	}
	if job.MonitorScript != "" {
		argv, err := s.host.Script(cfg, job.MonitorScript, job.Interpreter)
		if err != nil {
			return err
		}
		monitor = argv[len(argv)-1]
	}
	if refusal := s.lifecycle(cfg, job.Prompt, script, monitor); refusal != "" {
		return errors.New(refusal)
	}
	if job.MonitorScript != "" && job.MonitorURL != "" {
		return errors.New("Monitor can watch either a script or a URL, not both.")
	}
	if job.NoAgent && job.Script == "" {
		return errors.New("Agentless jobs require a script to produce output.")
	}
	if job.NoAgent && job.Attach {
		return errors.New("Agentless jobs cannot attach to a persistent session.")
	}
	if job.NoAgent && inboxes(job.Deliver, job.FailureDeliver) {
		return errInboxScript
	}
	if spec.Wrap != nil {
		switch word := strings.ToLower(trimmed(spec.Wrap)); word {
		case "", WrapInherit:
			job.Wrap = nil
		case WrapOn, WrapOff:
			wrap := word == WrapOn
			job.Wrap = &wrap
		default:
			return fmt.Errorf("Invalid heading value %q: must be on, off, or inherit.", word)
		}
	}
	if spec.Mirror != nil {
		switch word := strings.ToLower(trimmed(spec.Mirror)); word {
		case "", WrapInherit:
			job.Mirror = nil
		case WrapOn, WrapOff:
			mirror := word == WrapOn
			job.Mirror = &mirror
		default:
			return fmt.Errorf("Invalid conversation value %q: must be on, off, or inherit.", word)
		}
	}
	if spec.Triage != nil {
		stage := *spec.Triage
		// An edit that only changes the rule keeps the threshold and format already set.
		if job.Triage != nil {
			stage.Threshold = cmp.Or(stage.Threshold, job.Triage.Threshold)
			stage.Format = cmp.Or(stage.Format, job.Triage.Format)
		}
		triage, err := triageOf(stage)
		if err != nil {
			return err
		}
		job.Triage = triage
	}
	if job.Triage != nil && job.Script == "" {
		return errors.New("Triage scores the items a job script prints, so the job needs a script.")
	}
	if job.Prompt == "" && len(job.Skills) == 0 && !job.NoAgent {
		return errors.New("Job requires a prompt or at least one skill.")
	}
	if spec.Repeat != nil {
		if *spec.Repeat <= 0 {
			job.Repeat.Times = nil
		} else {
			times := *spec.Repeat
			job.Repeat.Times = &times
		}
	}
	if spec.Schedule != nil {
		loc := jobZone(job, zone(cfg))
		schedule, err := ParseSchedule(*spec.Schedule, time.Now().In(loc))
		if err != nil {
			return err
		}
		schedule.Hash = job.ID
		// An edit that changes the schedule kind re-derives the repeat default create gives each kind, unless it sets repeat itself: a
		// one-time job made recurring would otherwise stop after one run, and a recurring job made one-time would never complete.
		if !creating && spec.Repeat == nil && schedule.Kind != job.Schedule.Kind {
			switch {
			case schedule.Kind == KindOnce && job.Repeat.Times == nil:
				once := 1
				job.Repeat.Times = &once
			case job.Schedule.Kind == KindOnce && job.Repeat.Times != nil && *job.Repeat.Times == 1:
				job.Repeat.Times = nil
			}
		}
		job.Schedule = schedule
		// A one-time job set past its grace window would be retired at the next check, so the time must be in the future unless the
		// job opts into catching up.
		if schedule.Kind == KindOnce && (job.CatchUp == nil || !*job.CatchUp) &&
			time.Since(schedule.RunAt) > grace(job, cfg.GetDuration(cronconfig.Grace), loc) {
			return fmt.Errorf("%s has already passed, so a one-time job cannot be scheduled for it. Pick a future time, or set catch-up "+
				"to run so it runs once now.", schedule.RunAt.In(loc).Format("Mon 2 Jan 2006 15:04"))
		}
		if schedule.Kind == KindOnce && spec.Repeat == nil && creating {
			once := 1
			job.Repeat.Times = &once
		}
		if job.State == Completed {
			job.State, job.Repeat.Completed = Scheduled, 0
		}
		next, err := NextRun(schedule, time.Time{}, time.Now(), loc, 0)
		if err != nil {
			return err
		}
		job.NextRunAt = time.Time{}
		if job.Enabled {
			job.NextRunAt = next
		}
		job.unpark()
		// The new schedule supersedes an instant dispatched under the old one, so a run that never started cannot hand it back.
		job.Fired = time.Time{}
	} else if spec.Timezone != nil && job.Schedule.Kind == KindCron && job.Runnable() {
		// Recompute next run when the timezone changes on an active cron job.
		next, err := NextRun(job.Schedule, time.Time{}, time.Now(), jobZone(job, zone(cfg)), job.Repeat.Completed)
		if err != nil {
			return err
		}
		job.NextRunAt, job.Fired = next, time.Time{}
		job.unpark()
	}
	return nil
}

// Guarding hands the scheduler the approvals host whose lifecycle guard refuses jobs that would stop or restart the server.
func (s *Scheduler) Guarding(guard *approvals.Approvals) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.approvals = guard
}

// lifecycle returns why a job whose prompt, script or monitor script (resolved paths, empty when absent) would stop, restart or uninstall
// the server cannot be saved, or empty when it may be saved. A script the guard cannot scan is refused too.
func (s *Scheduler) lifecycle(cfg *config.Config, prompt, script, monitor string) string {
	s.mu.Lock()
	guard := s.approvals
	s.mu.Unlock()
	if guard == nil {
		return ""
	}
	if refusal := guard.CronJob(cfg, prompt, script); refusal != "" || monitor == "" {
		return refusal
	}
	return guard.CronJob(cfg, "", monitor)
}

// Pause pauses the job matching ref with an optional reason.
func (s *Scheduler) Pause(ctx context.Context, cfg *config.Config, ref, why string) (*Job, error) {
	return s.PauseUntil(ctx, cfg, ref, why, time.Time{})
}

// Resume unpauses the job matching ref and re-registers it with any external clock.
func (s *Scheduler) Resume(ctx context.Context, cfg *config.Config, ref string) (*Job, error) {
	job, err := s.change(ctx, cfg, ref, func(job *Job) error {
		if job.State == Completed {
			return errors.New("Job has completed all scheduled runs. Update its schedule to run it again.")
		}
		return resume(job, time.Now(), zone(cfg), cfg.GetDuration(cronconfig.Grace))
	})
	if err != nil {
		return nil, err
	}
	// Re-register with the external clock on resume to retry any prior registration failure.
	return job, s.register(ctx, cfg, job)
}

func (s *Scheduler) change(ctx context.Context, cfg *config.Config, ref string, change func(job *Job) error) (*Job, error) {
	var out *Job
	err := storeOf(cfg).Change(ctx, func(jobs []*Job) ([]*Job, error) {
		job, err := Find(jobs, ref)
		if err != nil {
			return nil, err
		}
		out = job
		return jobs, change(job)
	})
	if err == nil {
		s.changed(cfg)
	}
	return out, err
}

// Remove deletes the job matching ref, cleans up its stored state, and cancels any active run.
func (s *Scheduler) Remove(ctx context.Context, cfg *config.Config, ref string) (*Job, error) {
	return s.RemoveFrom(ctx, cfg, ref, "")
}

// RemoveFrom deletes the job matching ref like Remove, asked for from session. When session is a live run of that same job, such as a
// job told to remove itself once its work is done, the run is not stopped: it finishes, and its result is still delivered although
// there is no job left to book it on.
func (s *Scheduler) RemoveFrom(ctx context.Context, cfg *config.Config, ref, session string) (*Job, error) {
	store := storeOf(cfg)
	var gone *Job
	err := store.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		job, err := Find(jobs, ref)
		if err != nil {
			return nil, err
		}
		gone = job
		return slices.DeleteFunc(jobs, func(j *Job) bool { return j == job }), nil
	})
	if err != nil {
		return nil, err
	}
	store.forget(gone.ID)
	s.forgetIncidents(ctx, cfg, gone.ID)
	if s.ownRun(cfg, gone.ID, session) {
		s.mu.Lock()
		s.removing[cfg.Profile()+"/"+gone.ID] = true
		s.mu.Unlock()
	} else {
		s.host.CancelOf(cfg.Profile(), Source, gone.ID, "Job was removed.")
	}
	s.changed(cfg)
	return gone, nil
}

// ownRun reports whether session is the session of a live run of job id.
func (s *Scheduler) ownRun(cfg *config.Config, id, session string) bool {
	if session == "" {
		return false
	}
	return slices.ContainsFunc(s.host.Live(cfg.Profile()), func(record runner.Record) bool {
		return record.Source == Source && record.Origin == id && record.Session == session
	})
}

// removedBySelf reports, once, whether job id was removed by its own run (RemoveFrom), so that run delivers its result.
func (s *Scheduler) removedBySelf(cfg *config.Config, id string) bool {
	key := cfg.Profile() + "/" + id
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := s.removing[key]
	delete(s.removing, key)
	return removed
}

// List returns all profile jobs with runnable jobs ordered by next run time first.
func (s *Scheduler) List(cfg *config.Config) ([]*Job, error) {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(jobs, func(a, b *Job) int {
		if a.Runnable() != b.Runnable() {
			if a.Runnable() {
				return -1
			}
			return 1
		}
		switch {
		case a.NextRunAt.IsZero() && b.NextRunAt.IsZero():
			return 0
		case a.NextRunAt.IsZero():
			return 1
		case b.NextRunAt.IsZero():
			return -1
		}
		return cmp.Compare(a.NextRunAt.UnixNano(), b.NextRunAt.UnixNano())
	})
	return jobs, nil
}

// Running reports whether the job currently has an active run lock.
func (s *Scheduler) Running(cfg *config.Config, id string) bool {
	return storeOf(cfg).busy(id)
}

// Served reports whether an icebath process on this computer runs cfg's schedules, so saved jobs will fire.
func (s *Scheduler) Served(cfg *config.Config) bool {
	return s.host.Served(cfg.Profile())
}

// Note sets or removes a key in the job's persistent notepad. Every run of the job reads the notepad, so for a job with unattended
// writable folders a sender who may not lower a protection is refused, as a change to its prompt is (steered).
func (s *Scheduler) Note(ctx context.Context, cfg *config.Config, id, key, value string) error {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return err
	}
	job, err := Find(jobs, id)
	if err != nil {
		return err
	}
	if err := steered(ctx, job, true); err != nil {
		return err
	}
	return storeOf(cfg).Note(ctx, job.ID, key, value)
}

// Rename moves the note from of the job's persistent notepad to key in one write, with value as its value, or the value it has when
// value is empty. It is held to the same guard as Note.
func (s *Scheduler) Rename(ctx context.Context, cfg *config.Config, id, from, key, value string) error {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return err
	}
	job, err := Find(jobs, id)
	if err != nil {
		return err
	}
	if err := steered(ctx, job, true); err != nil {
		return err
	}
	return storeOf(cfg).Rename(ctx, job.ID, from, key, value)
}

// JobOf returns the ID of the job whose scheduled run session is, or "" when session is no run of a job.
func (s *Scheduler) JobOf(ctx context.Context, cfg *config.Config, session string) string {
	attempt, ok, err := s.host.RunOf(ctx, cfg, session)
	if err != nil || !ok || attempt.Source != Source {
		return ""
	}
	return attempt.Origin
}

// Notes returns all entries in the job's persistent notepad.
func (s *Scheduler) Notes(ctx context.Context, cfg *config.Config, id string) (map[string]string, error) {
	return storeOf(cfg).Notes(ctx, id)
}

// Entries returns the job's notepad entries with when each was last set.
func (s *Scheduler) Entries(ctx context.Context, cfg *config.Config, id string) (map[string]Note, error) {
	return storeOf(cfg).Entries(ctx, id)
}

// History returns the job's most recent run and delivery attempts from the run ledger, newest first, at most limit of them.
func (s *Scheduler) History(cfg *config.Config, id string, limit int) ([]runner.Attempt, error) {
	return s.host.Attempts(cfg, runner.Query{Source: Source, Origin: id, Limit: limit})
}

// FailedRuns counts the runs of job id that failed, as the run ledger records them, including the ones no incident still holds, and
// returns when the newest of them was claimed, zero when there is none.
func (s *Scheduler) FailedRuns(cfg *config.Config, id string) (int, time.Time, error) {
	failed := runner.Query{Kind: runner.KindRun, Source: Source, Origin: id, Status: runner.AttemptFailed}
	total, err := s.host.AttemptsTotal(cfg, failed)
	if err != nil || total == 0 {
		return 0, time.Time{}, err
	}
	failed.Limit = 1
	latest, err := s.host.Attempts(cfg, failed)
	if err != nil {
		return 0, time.Time{}, err
	}
	if len(latest) == 0 {
		return total, time.Time{}, nil
	}
	return total, latest[0].Claimed, nil
}

// Outputs lists the saved outputs of job id, newest first.
func (s *Scheduler) Outputs(cfg *config.Config, id string) ([]Output, error) {
	return storeOf(cfg).Runs(id)
}

// Suggest adds a pending job suggestion for the user to accept or dismiss.
func (s *Scheduler) Suggest(ctx context.Context, cfg *config.Config, suggestion Suggestion) (*Suggestion, error) {
	made, err := storeOf(cfg).Suggest(ctx, suggestion)
	if err != nil {
		return nil, err
	}
	s.raise(cfg)
	return made, nil
}
