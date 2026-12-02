package migrate

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct {
	scheduler *server.Scheduler
}

// Work another agent ran on a schedule, made a scheduled job of the profile through the scheduler's own checks; one the program still
// runs waits, paused, until the person resumes it, so it never runs twice
func Register(registry *migrate.Registry, scheduler *server.Scheduler) {
	l := landers{scheduler: scheduler}
	registry.Register(migrate.Landers{{Kind: migrate.Job{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// What of a job an import compares: its name, prompt and schedule
func digest(job *server.Job) string {
	if job == nil {
		return ""
	}
	return migrate.Digest([]string{job.Name, job.Prompt, job.Schedule.Display, strconv.FormatBool(job.Enabled)})
}

// The job of the profile of the name, nil for none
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

// Why the job can't be made, empty when it can
func check(v migrate.Job) string {
	switch {
	case strings.TrimSpace(v.Prompt) == "":
		return "It says nothing to do."
	case strings.TrimSpace(v.Schedule) == "":
		return "It runs on no schedule."
	}
	if _, err := server.ParseSchedule(v.Schedule, time.Now()); err != nil {
		return "Its schedule " + v.Schedule + " is none icebath reads: " + strs.Sentence(err.Error())
	}
	if v.Zone != "" {
		if _, err := time.LoadLocation(v.Zone); err != nil {
			return "Its time zone " + v.Zone + " is none this computer knows."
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
		return migrate.Fit{State: migrate.Refused, Why: "The scheduled jobs of the profile can't be read: " + strs.Sentence(err.Error())}
	}
	fit := migrate.Fit{To: "Scheduled jobs › " + v.Name, Digest: digest(held)}
	does := "Makes the scheduled job " + v.Name + ", " + v.Schedule
	if v.Paused {
		does += ", paused until you resume it"
		fit.Note = "It stays paused so it does not run here while the other program still runs it; resume it on the Scheduled jobs page."
	}
	switch {
	case held == nil:
		fit.State, fit.Does = migrate.Fresh, does
	case held.Prompt == v.Prompt && held.Schedule.Display == shown(v.Schedule):
		fit.State, fit.Does = migrate.Same, "The job "+v.Name+" is set so already"
	default:
		fit.State, fit.Held = migrate.Differs, "a job "+v.Name+" that runs "+held.Schedule.Display
		fit.Does, fit.Settles = does, []migrate.Settle{migrate.Replace, migrate.Rename}
	}
	return fit
}

// A schedule as the scheduler shows it once read
func shown(schedule string) string {
	parsed, err := server.ParseSchedule(schedule, time.Now())
	if err != nil {
		return schedule
	}
	return parsed.Display
}

// What the scheduler is asked to make of the thing, a job under the name given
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
	// A job paused where it came from is made or replaced paused in the one save, so it never runs here before its pause
	if v.Paused {
		paused, why := true, "Brought in from another agent: resume it once that one no longer runs it."
		s.Paused, s.PausedReason = &paused, &why
	}
	return s
}

// A name of the job no job of the profile has: the name and imported, then numbered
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
		// Everything the replace may write is kept as it was, the schedule as text that reads back as the same schedule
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
	landed.Said = "Made the scheduled job " + job.Name + ", " + job.Schedule.Display
	if !job.Enabled {
		landed.Said += ", paused until you resume it"
	}
	landed.Said += "."
	return landed, nil
}

// A list of texts as the record of an import holds it: as it was written, or as it reads back from the record's file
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

// Removes a job the import made, or sets one it changed back, unless it changed since
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	jobs, err := l.scheduler.List(cfg)
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(jobs, func(j *server.Job) bool { return j.ID == landed.Name })
	if at < 0 {
		return "The job was gone already.", nil
	}
	job := jobs[at]
	if digest(job) != landed.Digest {
		return "The job " + job.Name + " changed since, so it stays as it is.", nil
	}
	if before, ok := landed.Before.(map[string]any); ok && landed.Did == migrate.Replaced {
		prompt, _ := before["prompt"].(string)
		schedule, _ := before["schedule"].(string)
		zone, _ := before["timezone"].(string)
		dir, _ := before["workdir"].(string)
		skills := texts(before["skills"])
		// Paused or running as it was, in the one save that sets back what the replace wrote: its prompt, schedule, skills, zone and folder
		paused, _ := before["paused"].(bool)
		back := server.Spec{Prompt: &prompt, Schedule: &schedule, Skills: &skills, Timezone: &zone, Workdir: &dir, Paused: &paused}
		said := "Set the job " + job.Name + " back as it was."
		// A job that had run all its runs is set back paused, as a schedule set anew would have it run again on its own
		if done, _ := before["completed"].(bool); done {
			why := "It had run all its runs before an import replaced it. Resume it to run it again."
			paused = true
			back.PausedReason = &why
			said = "Set the job " + job.Name + " back as it was, paused, as it had run all its runs."
		}
		if _, err := l.scheduler.Edit(ctx, cfg, job.ID, back); err != nil {
			return "", err
		}
		return said, nil
	}
	if _, err := l.scheduler.Remove(ctx, cfg, job.ID); err != nil {
		return "", err
	}
	return "Removed the scheduled job " + job.Name + ".", nil
}
