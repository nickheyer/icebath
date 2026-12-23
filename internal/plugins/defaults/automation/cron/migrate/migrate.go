package migrate

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type landers struct {
	scheduler *server.Scheduler
}

// Register registers the migration lander for importing scheduled jobs from other agents.
func Register(registry *migrate.Registry, scheduler *server.Scheduler) {
	l := landers{scheduler: scheduler}
	registry.Register(migrate.Landers{{Kind: migrate.Job{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// digest computes a content hash of a job's key fields for import change detection.
func digest(job *server.Job) string {
	if job == nil {
		return ""
	}
	return migrate.Digest([]string{job.Name, job.Prompt, job.Schedule.Display, strconv.FormatBool(job.Enabled)})
}

// named finds a job in the profile by case-insensitive name, or returns nil if not found.
func (l landers) named(cfg *config.Config, name string) (*server.Job, error) {
	jobs, err := l.scheduler.List(cfg)
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(jobs, func(j *server.Job) bool { return strings.EqualFold(j.Name, name) })
	if at < 0 {
		return nil, nil
	}
	return jobs[at], nil
}

// check validates an imported job definition and returns a refusal reason if invalid.
func check(v migrate.Job) string {
	switch {
	case strings.TrimSpace(v.Prompt) == "":
		return "Missing job prompt."
	case strings.TrimSpace(v.Schedule) == "":
		return "Missing job schedule."
	}
	if _, err := server.ParseSchedule(v.Schedule, time.Now()); err != nil {
		return "Invalid schedule " + v.Schedule + ": " + strs.Sentence(err.Error())
	}
	if v.Zone != "" {
		if _, err := time.LoadLocation(v.Zone); err != nil {
			return "Unknown time zone " + v.Zone + "."
		}
	}
	return ""
}

func (l landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Job)
	if why := check(v); why != "" {
		return migrate.Fit{State: migrate.Refused, Why: why}
	}
	held, err := l.named(cfg, v.Name)
	if err != nil {
		return migrate.Fit{State: migrate.Refused, Why: "Could not read profile scheduled jobs: " + strs.Sentence(err.Error())}
	}
	fit := migrate.Fit{To: "Scheduled jobs › " + v.Name, Digest: digest(held)}
	does := "Creates scheduled job " + v.Name + " (" + v.Schedule + ")"
	if v.Paused {
		does += ", paused until resumed"
		fit.Note = "Stays paused so it does not run here while the other agent still runs it. Resume it with /cron resume " + v.Name + "."
	}
	switch {
	case held == nil:
		fit.State, fit.Does = migrate.Fresh, does
	case held.Prompt == v.Prompt && held.Schedule.Display == shown(v.Schedule):
		fit.State, fit.Does = migrate.Same, "Job "+v.Name+" already matches"
	default:
		fit.State, fit.Held = migrate.Differs, "existing job "+v.Name+" ("+held.Schedule.Display+")"
		fit.Does, fit.Settles = does, []migrate.Settle{migrate.Replace, migrate.Rename}
	}
	return fit
}

// shown formats a schedule string using the scheduler's canonical display representation.
func shown(schedule string) string {
	parsed, err := server.ParseSchedule(schedule, time.Now())
	if err != nil {
		return schedule
	}
	return parsed.Display
}

// spec converts an imported job into a scheduler Spec using the given target name.
func spec(v migrate.Job, name string) server.Spec {
	s := server.Spec{Name: &name, Prompt: &v.Prompt, Schedule: &v.Schedule}
	if len(v.Skills) > 0 {
		s.Skills = &v.Skills
	}
	if v.Zone != "" {
		s.Timezone = &v.Zone
	}
	if v.Workdir != "" {
		s.Workdir = &v.Workdir
	}
	// Apply paused state atomically during creation/update so the job cannot fire beforehand.
	if v.Paused {
		paused, why := true, "Imported from another agent. Resume it once that agent no longer runs it."
		s.Paused, s.PausedReason = &paused, &why
	}
	return s
}

// free returns an unused job name derived from name with an "(imported)" or "(imported N)" suffix.
func (l landers) free(cfg *config.Config, name string) string {
	candidate := name + " (imported)"
	for n := 2; ; n++ {
		if held, err := l.named(cfg, candidate); err != nil || held == nil {
			return candidate
		}
		candidate = name + " (imported " + strconv.Itoa(n) + ")"
	}
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, settle migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Job)
	if why := check(v); why != "" {
		return migrate.Landed{}, errors.New(why)
	}
	held, err := l.named(cfg, v.Name)
	if err != nil {
		return migrate.Landed{}, err
	}
	landed := migrate.Landed{Did: migrate.Added}
	var job *server.Job
	switch {
	case held != nil && settle == migrate.Replace:
		landed.Did = migrate.Replaced
		// Snapshot all fields that Edit may overwrite so undo can restore them.
		landed.Before = map[string]any{"prompt": held.Prompt, "schedule": held.Schedule.Typed(), "paused": !held.Enabled,
			"skills": held.Skills, "timezone": held.Timezone, "workdir": held.Workdir, "completed": held.State == server.Completed}
		if job, err = l.scheduler.Edit(ctx, cfg, held.ID, spec(v, held.Name)); err != nil {
			return migrate.Landed{}, err
		}
	case held != nil:
		landed.Did = migrate.Renamed
		if job, err = l.scheduler.Create(ctx, cfg, spec(v, l.free(cfg, v.Name))); err != nil {
			return migrate.Landed{}, err
		}
	default:
		if job, err = l.scheduler.Create(ctx, cfg, spec(v, v.Name)); err != nil {
			return migrate.Landed{}, err
		}
	}
	landed.Name, landed.Digest = job.ID, digest(job)
	landed.Said = "Created scheduled job " + job.Name + " (" + job.Schedule.Display + ")"
	if !job.Enabled {
		landed.Said += ", paused until resumed"
	}
	landed.Said += "."
	return landed, nil
}

// texts normalizes a string slice stored in memory or decoded from JSON as []any.
func texts(kept any) []string {
	switch list := kept.(type) {
	case []string:
		return slices.Clone(list)
	case []any:
		out := make([]string, 0, len(list))
		for _, each := range list {
			if text, ok := each.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return []string{}
}

// undo deletes a newly imported job or restores a replaced job if it has not been modified since import.
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	jobs, err := l.scheduler.List(cfg)
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(jobs, func(j *server.Job) bool { return j.ID == landed.Name })
	if at < 0 {
		return "Job already deleted.", nil
	}
	job := jobs[at]
	if digest(job) != landed.Digest {
		return "Job " + job.Name + " was modified after import and was left unchanged.", nil
	}
	if before, ok := landed.Before.(map[string]any); ok && landed.Did == migrate.Replaced {
		prompt, _ := before["prompt"].(string)
		schedule, _ := before["schedule"].(string)
		zone, _ := before["timezone"].(string)
		dir, _ := before["workdir"].(string)
		skills := texts(before["skills"])
		// Restore prompt, schedule, skills, timezone, workdir, and pause state atomically.
		paused, _ := before["paused"].(bool)
		back := server.Spec{Prompt: &prompt, Schedule: &schedule, Skills: &skills, Timezone: &zone, Workdir: &dir, Paused: &paused}
		said := "Restored job " + job.Name + "."
		// Keep previously completed one-time jobs paused so re-applying the schedule does not trigger an unwanted run.
		if done, _ := before["completed"].(bool); done {
			why := "Completed all runs before the import replaced it. Resume it to run again."
			paused = true
			back.PausedReason = &why
			said = "Restored job " + job.Name + " (paused because it had finished all runs)."
		}
		if _, err := l.scheduler.Edit(ctx, cfg, job.ID, back); err != nil {
			return "", err
		}
		return said, nil
	}
	if _, err := l.scheduler.Remove(ctx, cfg, job.ID); err != nil {
		return "", err
	}
	return "Removed scheduled job " + job.Name + ".", nil
}
