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

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a person or the agent sets of a job: nil fields are left as they are when it changes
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
	// Runs missed while icebath was off: run once, skip, or empty for the profile's setting
	CatchUp *string
	Attach  *bool
	Origin  *runner.Origin
	// Suggestion or blueprint the job is made from
	FromSuggestion string
	// Made paused, with the reason, for a person to look at before it runs. On a change, paused with the reason or resumed in the save of
	// the change (pauses.go)
	Paused       *bool
	PausedReason *string
	// Held to the main model as it is now, or let follow it again. A model named beside it wins (pins.go)
	Pinned *bool
	// How fast its provider serves its runs: normal, slow, fast or ultrafast, or empty for Speed of the jobs settings
	Speed *string
	// Writable lists the folders its runs change without asking, besides the session's folder.
	Writable *[]string
}

// Most jobs a profile holds
const maxJobs = 200

// Makes a job of the spec, which needs a schedule and a prompt, a skill or a script
func (s *Scheduler) Create(ctx context.Context, cfg *config.Config, spec Spec) (*Job, error) {
	if spec.Schedule == nil || strings.TrimSpace(*spec.Schedule) == "" {
		return nil, errors.New("A job needs a schedule. " + ScheduleHelp)
	}
	job := &Job{ID: strs.Random(12), Enabled: true, State: Scheduled, CreatedAt: time.Now(), Deliver: runner.FromOrigin,
		FromSuggestion: spec.FromSuggestion}
	if err := s.apply(cfg, job, spec, true); err != nil {
		return nil, err
	}
	// Made paused, it waits for a person to resume it, alpha's reason said when none is given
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
			return nil, fmt.Errorf("The profile has %d jobs, which is the limit. Remove some first.", maxJobs)
		}
		if job.Name != "" && slices.ContainsFunc(jobs, func(j *Job) bool { return strings.EqualFold(j.Name, job.Name) }) {
			return nil, fmt.Errorf("There is a job named %s already. Give this one another name.", job.Name)
		}
		return append(jobs, job), nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(cfg)
	// The job is saved first and then registered with the outside clock, as alpha's is, so a failed registration never loses it
	return job, s.register(ctx, cfg, job)
}

// Changes the job of the reference as the spec says, then registers it with the outside clock of the profile again
func (s *Scheduler) Edit(ctx context.Context, cfg *config.Config, ref string, spec Spec) (*Job, error) {
	// A model the change pins or names is put to the guards of models first, outside the lock of the jobs, as they may read prices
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
			return nil, fmt.Errorf("There is a job named %s already.", changed.Name)
		}
		// Paused or resumed in the save of the change where the spec says so, as alpha's one update is, so a change that is refused keeps
		// nothing of itself. A job that is as the spec says already is left
		if spec.Paused != nil && *spec.Paused == changed.Enabled {
			now := time.Now()
			switch {
			case *spec.Paused:
				err = pause(&changed, trimmed(spec.PausedReason), time.Time{}, now)
			case changed.State == Completed:
				err = errors.New("That job has run all its runs. Change its schedule to run it again.")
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

// The speed a job keeps, by its word: normal, slow, fast or ultrafast, empty for Speed of the jobs settings. Refused for any other word
func jobSpeed(word string) (string, error) {
	if word == "" {
		return "", nil
	}
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		return "", errors.New("A job's speed is normal, slow, fast or ultrafast.")
	}
	return provider.TierWord(tier), nil
}

func trimmed(p *string) string {
	return strings.TrimSpace(strs.Deref(p))
}

// Sets what the spec gives on the job and checks the whole job after
func (s *Scheduler) apply(cfg *config.Config, job *Job, spec Spec, creating bool) error {
	if spec.Name != nil {
		job.Name = trimmed(spec.Name)
	}
	if spec.Prompt != nil {
		cleaned, removed := stripInvisible(trimmed(spec.Prompt))
		if len(removed) > 0 {
			log.Warn().Str("job", job.ID).Strs("removed", removed).Msg("Stripped invisible unicode from scheduled job prompt")
		}
		cleaned = strings.TrimSpace(cleaned)
		if problem := Scan(cleaned); problem != "" {
			return errors.New(problem)
		}
		job.Prompt = cleaned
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
				return fmt.Errorf("There is no time zone %s. Use a name such as America/New_York.", job.Timezone)
			}
		}
	}
	if spec.Grace != nil {
		job.Grace = max(*spec.Grace, 0)
	}
	if spec.Limit != nil {
		job.Limit = max(*spec.Limit, 0)
		if job.Limit > 0 && job.Limit < time.Minute {
			return errors.New("A job's run may take no less than a minute. Give its limit as 1m or more, or none for no limit.")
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
			return fmt.Errorf("Runs missed are run or skipped, not %s. Leave it empty for the profile's setting.", word)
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
	// A job made where nothing can be delivered back, such as on the Jobs screen, tells its results in the app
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
		return errors.New("The job's folder must be a full path, such as ~/projects/site.")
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
		return errors.New("A monitor watches a script or an address, not both.")
	}
	if job.NoAgent && job.Script == "" {
		return errors.New("A job without the agent needs a script, whose output is its result.")
	}
	if job.NoAgent && job.Attach {
		return errors.New("An agentless job can't keep one session.")
	}
	if job.Prompt == "" && len(job.Skills) == 0 && !job.NoAgent {
		return errors.New("A job needs a prompt or a skill to tell the agent what to do.")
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
		// A cron expression read in another zone runs at other times from now on
		next, err := NextRun(job.Schedule, time.Time{}, time.Now(), jobZone(job, zone(cfg)), job.Repeat.Completed)
		if err != nil {
			return err
		}
		job.NextRunAt = next
		job.unpark()
	}
	return nil
}

// Pauses the job, saying why
func (s *Scheduler) Pause(ctx context.Context, cfg *config.Config, ref, why string) (*Job, error) {
	return s.PauseUntil(ctx, cfg, ref, why, time.Time{})
}

// Resumes a paused job now, a run that came while it was paused kept due for its misfire rule (claims.go)
func (s *Scheduler) Resume(ctx context.Context, cfg *config.Config, ref string) (*Job, error) {
	job, err := s.change(ctx, cfg, ref, func(job *Job) error {
		if job.State == Completed {
			return errors.New("That job has run all its runs. Change its schedule to run it again.")
		}
		return resume(job, time.Now(), zone(cfg))
	})
	if err != nil {
		return nil, err
	}
	// Resuming registers the job with the outside clock again, which retries a registration that failed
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

// Removes the job and what is kept of it, stopping its run going on in this icebath or another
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
	s.host.CancelOf(cfg.Profile(), Source, gone.ID, "The job was removed.")
	s.changed(cfg)
	return gone, nil
}

// Jobs of the profile, those due soonest first and those that don't run last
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

// Whether the job runs now, in this icebath or another
func (s *Scheduler) Running(cfg *config.Config, id string) bool {
	return storeOf(cfg).busy(id)
}

// Stops the job's run going on in this icebath or another, how many runs it stopped
func (s *Scheduler) Cancel(cfg *config.Config, id string) int {
	return s.host.CancelOf(cfg.Profile(), Source, id, "The job's run was cancelled.")
}

// Sets a note of the job's notepad, removed when the value is empty
func (s *Scheduler) Note(ctx context.Context, cfg *config.Config, id, key, value string) error {
	return storeOf(cfg).Note(ctx, id, key, value)
}

// Notes of the job's notepad
func (s *Scheduler) Notes(ctx context.Context, cfg *config.Config, id string) (map[string]string, error) {
	return storeOf(cfg).Notes(ctx, id)
}

// Offers the user a job they take or dismiss
func (s *Scheduler) Suggest(ctx context.Context, cfg *config.Config, suggestion Suggestion) (*Suggestion, error) {
	return storeOf(cfg).Suggest(ctx, suggestion)
}
