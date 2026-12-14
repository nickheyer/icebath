package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
)

// A job store can be merged from an authored one, such as the jobs.json a profile distribution ships. The authored store owns each job's
// definition (its prompt, schedule, delivery and settings); the scheduler owns the rest (run counts, next and last runs, failures,
// pauses, claims), so a merge refreshes the definition and keeps the state.

// define copies the authored definition fields of from onto to: the fields a job's author sets, as opposed to the ones the scheduler
// advances.
func define(to, from *Job) {
	to.Name, to.Prompt, to.Skills = from.Name, from.Prompt, slices.Clone(from.Skills)
	to.Model, to.Provider, to.ReasoningEffort, to.Speed = from.Model, from.Provider, from.ReasoningEffort, from.Speed
	to.Script, to.Interpreter, to.NoAgent = from.Script, from.Interpreter, from.NoAgent
	to.MonitorScript, to.MonitorURL = from.MonitorScript, from.MonitorURL
	to.ContextFrom, to.Schedule = slices.Clone(from.ContextFrom), from.Schedule
	to.Deliver, to.FailureDeliver, to.Origin = from.Deliver, from.FailureDeliver, nil
	if from.Origin != nil {
		origin := *from.Origin
		to.Origin = &origin
	}
	to.EnabledToolsets = nil
	if from.EnabledToolsets != nil {
		toolsets := slices.Clone(*from.EnabledToolsets)
		to.EnabledToolsets = &toolsets
	}
	to.Workdir, to.Writable, to.Attach, to.Timezone = from.Workdir, slices.Clone(from.Writable), from.Attach, from.Timezone
	to.Grace, to.Limit, to.CatchUp, to.Wrap, to.Triage = from.Grace, from.Limit, nil, nil, nil
	if from.CatchUp != nil {
		catchUp := *from.CatchUp
		to.CatchUp = &catchUp
	}
	if from.Wrap != nil {
		wrap := *from.Wrap
		to.Wrap = &wrap
	}
	to.Mirror = nil
	if from.Mirror != nil {
		mirror := *from.Mirror
		to.Mirror = &mirror
	}
	if from.Triage != nil {
		triage := *from.Triage
		to.Triage = &triage
	}
}

// merged refreshes local's definition from authored while keeping local's scheduler state, and returns the merged job. A schedule or
// time zone change re-anchors the next run, because the instant on file belongs to the old schedule. It fails when the authored schedule
// or time zone cannot be used.
func merged(local, authored *Job, now time.Time, loc *time.Location) (*Job, error) {
	out := local.clone()
	define(out, authored)
	out.Repeat = Repeat{Completed: local.Repeat.Completed}
	if authored.Repeat.Times != nil {
		times := *authored.Repeat.Times
		out.Repeat.Times = &times
	}
	if out.Timezone != "" {
		if _, err := time.LoadLocation(out.Timezone); err != nil {
			return nil, fmt.Errorf("unknown time zone %q", out.Timezone)
		}
	}
	out.Schedule.Hash = out.ID
	switch out.Schedule.Kind {
	case KindCron:
		if _, err := crontab.Parse(out.Schedule.Expr, out.ID); err != nil {
			return nil, err
		}
	case KindInterval:
		if out.Schedule.Every <= 0 {
			return nil, fmt.Errorf("interval schedule %q has no length", out.Schedule.Display)
		}
	case KindOnce:
		if out.Schedule.RunAt.IsZero() {
			return nil, fmt.Errorf("one-time schedule %q has no time", out.Schedule.Display)
		}
	default:
		return nil, fmt.Errorf("unknown schedule kind %q", out.Schedule.Kind)
	}
	if out.Schedule.key() == local.Schedule.key() && out.Schedule.Kind == local.Schedule.Kind && out.Timezone == local.Timezone &&
		out.Schedule.RunAt.Equal(local.Schedule.RunAt) {
		return out, nil
	}
	// The authored schedule supersedes an instant dispatched under the old one, so a run that never started cannot hand it back.
	out.unpark()
	out.Fired = time.Time{}
	if !out.Runnable() {
		out.NextRunAt = time.Time{}
		return out, nil
	}
	if out.Schedule.Kind == KindOnce && out.Schedule.RunAt.Before(now) && out.Repeat.Completed == 0 {
		return nil, fmt.Errorf("its one-time schedule %s is already in the past", out.Schedule.RunAt.Format(time.DateTime))
	}
	next, err := NextRun(out.Schedule, time.Time{}, now, jobZone(out, loc), out.Repeat.Completed)
	if err != nil {
		return nil, err
	}
	out.NextRunAt = next
	return out, nil
}

// Import merges authored job definitions into the store under its lock, matching jobs by ID. Known jobs keep their scheduler state; jobs
// new to the store arrive paused with reason, so nothing runs before the user resumes it. Nothing is written when a definition cannot be
// merged: the error names the job.
func (s *Store) Import(ctx context.Context, authored []*Job, reason string, loc *time.Location) error {
	now := time.Now()
	return s.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		pending := map[string]*Job{}
		var order []string
		for _, job := range authored {
			if job == nil || job.ID == "" {
				continue
			}
			if _, seen := pending[job.ID]; !seen {
				order = append(order, job.ID)
			}
			pending[job.ID] = job
		}
		out := make([]*Job, 0, len(jobs)+len(pending))
		for _, local := range jobs {
			incoming, ok := pending[local.ID]
			if !ok {
				out = append(out, local)
				continue
			}
			delete(pending, local.ID)
			job, err := merged(local, incoming, now, loc)
			if err != nil {
				return nil, fmt.Errorf("Scheduled job %q could not be imported: %w.", incoming.Title(), err)
			}
			out = append(out, job)
		}
		for _, id := range order {
			incoming, ok := pending[id]
			if !ok {
				continue
			}
			seed := &Job{ID: id, Enabled: false, State: Paused, PausedAt: now, PausedReason: reason, CreatedAt: now}
			job, err := merged(seed, incoming, now, loc)
			if err != nil {
				return nil, fmt.Errorf("Scheduled job %q could not be imported: %w.", incoming.Title(), err)
			}
			out = append(out, job)
		}
		if len(out) > maxJobs {
			return nil, fmt.Errorf("Importing these jobs would pass the limit of %d jobs per profile. Remove existing jobs first.", maxJobs)
		}
		return out, nil
	})
}

// Distributor merges the jobs.json a profile distribution ships into the installed profile's job store instead of replacing it, so an
// update refreshes job definitions without resetting run state, and new jobs wait paused for review.
type Distributor struct {
	Scheduler *Scheduler
}

// distributed is the path, inside a profile, of the file the Distributor merges.
var distributed = []string{"cron", "jobs.json"}

// Distributes reports whether the distribution file at rel is the job store.
func (d Distributor) Distributes(rel []string) bool { return slices.Equal(rel, distributed) }

// Distribute merges the shipped job store src into the job store dest of profile; jobs new to the profile are paused with reason.
func (d Distributor) Distribute(ctx context.Context, profile, src, dest, reason string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	store := &Store{dir: filepath.Dir(dest)}
	authored, err := store.decode(data)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(store.dir, 0o700); err != nil {
		return err
	}
	loc := time.Local
	if d.Scheduler != nil {
		loc = zone(d.Scheduler.config.In(profile))
	}
	return store.Import(ctx, authored, reason, loc)
}

// Stop halts any external clock and forgets cached scheduler state for profile before its folder moves or is deleted.
func (d Distributor) Stop(profile string) error {
	return d.Delete(profile)
}

// Delete forgets the in-process scheduler state of a deleted profile: its external clock, its dispatch hold, and its cached jobs.
func (d Distributor) Delete(profile string) error {
	if d.Scheduler == nil {
		return nil
	}
	s := d.Scheduler
	s.drop(profile)
	store := storeOf(s.config.In(profile))
	s.mu.Lock()
	delete(s.holding, store.dir)
	s.mu.Unlock()
	jobFiles.forget(store.path())
	return nil
}

// degraded reports whether an agent job's prompt is unusable: blank, or collapsed to the job's own name, which is not a prompt.
func degraded(job *Job) bool {
	if job.NoAgent {
		return false
	}
	prompt := strings.TrimSpace(job.Prompt)
	return prompt == "" || prompt == strings.TrimSpace(job.Name)
}

// HealPrompts restores the prompts of cfg's agent jobs that an update blanked or collapsed to the job name, from earlier, the jobs.json of
// the snapshot taken before the update. Only the prompt of a job the snapshot knows, with a usable prompt there, is put back, and only
// while it is still degraded, so a deliberate edit is never undone. It returns the IDs of the jobs restored.
func HealPrompts(ctx context.Context, cfg *config.Config, earlier []byte) ([]string, error) {
	store := storeOf(cfg)
	before, err := store.decode(earlier)
	if err != nil {
		return nil, err
	}
	prompts := map[string]string{}
	for _, job := range before {
		if job != nil && strings.TrimSpace(job.Prompt) != "" {
			prompts[job.ID] = job.Prompt
		}
	}
	if len(prompts) == 0 {
		return nil, nil
	}
	// A read without the lock keeps the healthy path free of lock files; the restore decides again under the lock.
	live, err := store.Load()
	if err != nil || !slices.ContainsFunc(live, func(job *Job) bool { _, ok := prompts[job.ID]; return ok && degraded(job) }) {
		return nil, err
	}
	var restored []string
	err = store.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		restored = nil
		for _, job := range jobs {
			if prompt, ok := prompts[job.ID]; ok && degraded(job) {
				job.Prompt = prompt
				restored = append(restored, job.ID)
			}
		}
		return jobs, nil
	})
	if err != nil {
		return nil, err
	}
	return restored, nil
}
