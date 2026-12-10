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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	Toolsets                  *[]string
	Workdir, Timezone         *string
	Grace, Limit              *time.Duration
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
				err = resume(&changed, now, zone(cfg))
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
		folders, err := filesconfig.JobFolders(*spec.Writable)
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
	if spec.Toolsets != nil {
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
						addresses[i] = "notice"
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
		job.Deliver = "notice"
		if resolved, err := s.host.Resolve(runner.FromOrigin, origin); err == nil && !nowhere {
			job.Deliver = resolved
		}
	}
	if job.Workdir != "" && !filepath.IsAbs(fsx.ExpandHome(job.Workdir)) {
		return errors.New("Working directory must be an absolute path, such as ~/projects/site.")
	}
	if job.Script != "" {
		if _, err := s.host.Script(cfg, job.Script, job.Interpreter); err != nil {
			return err
		}
	}
	if job.MonitorScript != "" {
		if _, err := s.host.Script(cfg, job.MonitorScript, job.Interpreter); err != nil {
			return err
		}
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
		job.Schedule = schedule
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
	} else if spec.Timezone != nil && job.Schedule.Kind == KindCron && job.Runnable() {
		// Recompute next run when the timezone changes on an active cron job.
		next, err := NextRun(job.Schedule, time.Time{}, time.Now(), jobZone(job, zone(cfg)), job.Repeat.Completed)
		if err != nil {
			return err
		}
		job.NextRunAt = next
		job.unpark()
	}
	return nil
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
		return resume(job, time.Now(), zone(cfg))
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
	s.host.CancelOf(cfg.Profile(), Source, gone.ID, "Job was removed.")
	s.changed(cfg)
	return gone, nil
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

// Cancel requests cancellation for any active run of job id and returns the number canceled.
func (s *Scheduler) Cancel(cfg *config.Config, id string) int {
	return s.host.CancelOf(cfg.Profile(), Source, id, "Job run was canceled.")
}

// Note sets or removes a key in the job's persistent notepad.
func (s *Scheduler) Note(ctx context.Context, cfg *config.Config, id, key, value string) error {
	return storeOf(cfg).Note(ctx, id, key, value)
}

// Notes returns all entries in the job's persistent notepad.
func (s *Scheduler) Notes(ctx context.Context, cfg *config.Config, id string) (map[string]string, error) {
	return storeOf(cfg).Notes(ctx, id)
}

// Suggest adds a pending job suggestion for the user to accept or dismiss.
func (s *Scheduler) Suggest(ctx context.Context, cfg *config.Config, suggestion Suggestion) (*Suggestion, error) {
	return storeOf(cfg).Suggest(ctx, suggestion)
}
