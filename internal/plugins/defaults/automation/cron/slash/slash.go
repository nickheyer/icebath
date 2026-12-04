package slash

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	config    *config.Config
	scheduler *server.Scheduler
	sessions  *sessions.Registry
}

// /cron in every session and chat app: the jobs of the profile, their incidents, acknowledging one, and pausing or resuming a job, so a
// failure told in a session or a chat app is answered from there
func Register(registry *slash.Registry, cfg *config.Config, scheduler *server.Scheduler, stores *sessions.Registry) {
	registry.Register(commands{config: cfg, scheduler: scheduler, sessions: stores})
}

// Words /cron takes
const usage = "[list|incidents [<job>]|ack <incident>|pause <job> [until <time>]|resume <job> [at <time>]|delays|lift <provider>|" +
	"explain <schedule>]"

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "cron", Usage: usage,
		Help: "List jobs, incidents and limit delays, explain a schedule, acknowledge an incident, lift a delay, or pause or resume a job",
		Run:  c.run}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	verb, rest, _ := strings.Cut(strings.TrimSpace(call.Argument), " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(verb) {
	case "", "list":
		return c.list(cfg)
	case "incidents":
		return c.incidents(cfg, rest)
	case "ack":
		if rest == "" {
			return "", fmt.Errorf("Usage: /cron ack <incident>. /cron incidents lists them.")
		}
		i, err := c.scheduler.Ack(ctx, cfg, rest)
		if err != nil {
			return "", err
		}
		return "Acknowledged incident " + i.ID + ". Failures with the same error are no longer reported. A failure with another error opens a new incident.", nil
	case "delays":
		return c.holds(cfg), nil
	case "explain":
		if rest == "" {
			return "", fmt.Errorf("Usage: /cron explain <schedule>, such as /cron explain 0 9 * * 1-5.")
		}
		return explain(cfg, rest)
	case "lift":
		if rest == "" {
			return "", fmt.Errorf("Usage: /cron lift <provider>. /cron delays lists the active delays.")
		}
		h, err := c.scheduler.Lift(ctx, cfg, rest)
		if err != nil {
			return "", err
		}
		return "Lifted the delay on " + h.Provider + ". Its jobs run again at the next check, and each missed run follows its catch-up setting.", nil
	case "pause", "resume":
		if rest == "" {
			return "", fmt.Errorf("Usage: /cron pause <job> [until <time>], or /cron resume <job> [at <time>].")
		}
		// A time after the job: pause until it, or resume at it, or run a one-time job that ran once more at it
		ref, when := rest, ""
		for _, word := range []string{" until ", " at "} {
			if before, after, found := strings.Cut(strings.ToLower(rest), word); found {
				ref, when = strings.TrimSpace(rest[:len(before)]), strings.TrimSpace(after)
				break
			}
		}
		at := time.Time{}
		if when != "" {
			loc := time.Local
			if z, err := cfg.Zone(); err == nil && z != nil {
				loc = z
			}
			parsed, err := server.ParseUntil(when, time.Now().In(loc))
			if err != nil {
				return "", err
			}
			at = parsed
		}
		if strings.EqualFold(verb, "pause") {
			job, err := c.scheduler.PauseUntil(ctx, cfg, ref, "Paused with /cron pause.", at)
			if err != nil {
				return "", err
			}
			if !at.IsZero() {
				return "Paused " + job.Title() + " until " + at.Format("Mon 2 Jan 15:04") + ", then it resumes automatically.", nil
			}
			return "Paused " + job.Title() + ". It runs again once resumed.", nil
		}
		job, err := c.scheduler.ResumeAt(ctx, cfg, ref, at)
		if err != nil {
			return "", err
		}
		if !job.ResumeAt.IsZero() {
			return job.Title() + " resumes " + job.ResumeAt.Local().Format("Mon 2 Jan 15:04") + ".", nil
		}
		return "Resumed " + job.Title() + ". A run missed while paused follows its catch-up setting.", nil
	}
	return "", fmt.Errorf("Usage: /cron %s", usage)
}

// The jobs of the profile, each with when it runs next and its open incident
func (c commands) list(cfg *config.Config) (string, error) {
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return "", err
	}
	if len(jobs) == 0 {
		return "There are no scheduled jobs. Make one on the Jobs screen, or ask the agent to schedule one.", nil
	}
	book := c.scheduler.Incidents(cfg)
	lines := []string{strs.Count(len(jobs), "scheduled job") + ":", ""}
	for _, job := range jobs {
		line := job.Title() + " (" + job.ID + "): " + job.Schedule.Display
		switch {
		case !job.Runnable():
			line += ", " + job.Effective()
		case !job.NextRunAt.IsZero():
			line += ", next " + job.NextRunAt.Local().Format("2006-01-02 15:04")
		}
		lines = append(lines, line, "  "+server.ExplainJob(cfg, job).Meaning)
		if job.State == server.Paused && !job.ResumeAt.IsZero() {
			lines = append(lines, "  ⏸ Paused until "+job.ResumeAt.Local().Format("Mon 2 Jan 15:04")+", then it resumes automatically.")
		}
		if pausing.Pinned(job.Provider, job.Model) {
			pinned := strs.Filled(job.Model, job.Provider)
			if job.Model != "" && job.Provider != "" {
				pinned = job.Model + " on " + job.Provider
			}
			lines = append(lines, "  📌 Pinned to "+pinned+", with no fallback models.")
		}
		if open := book.Of(job.ID, true); len(open) > 0 {
			lines = append(lines, "  ⚠ "+incidentLine(open[0]))
		}
		if h := c.scheduler.Holding(cfg, job); h != nil {
			lines = append(lines, "  ⏸ "+h.Said())
		}
		if job.Retry != nil {
			lines = append(lines, "  ↻ "+job.Retry.Said())
		}
	}
	return strings.Join(lines, "\n"), nil
}

// The providers whose limit holds jobs now, each with when it lifts and what it holds, and how to lift one
func (c commands) holds(cfg *config.Config) string {
	jobs, _ := c.scheduler.List(cfg)
	active := c.scheduler.Holds(cfg).Active(time.Now())
	if len(active) == 0 {
		return "No provider limit is delaying jobs."
	}
	lines := []string{strs.Count(len(active), "delay") + ", soonest to lift first:", ""}
	for _, h := range active {
		var held []string
		for _, job := range jobs {
			if by := c.scheduler.Holding(cfg, job); by != nil && by.Provider == h.Provider && job.Runnable() {
				held = append(held, job.Title())
			}
		}
		line := fmt.Sprintf("%s until %s, its %s since %s", h.Provider, h.Until.Local().Format(time.DateTime),
			strings.ReplaceAll(strs.Filled(h.Kind, "limit"), "_", " "), h.Since.Local().Format(time.DateTime))
		if len(held) > 0 {
			line += ": " + strs.AndMore(held, 6)
		}
		lines = append(lines, line+".")
	}
	return strings.Join(append(lines, "", "/cron lift <provider> runs its jobs again before its limit lifts."), "\n")
}

// The incidents of the profile, of one job when one is named, open ones first then the newest
func (c commands) incidents(cfg *config.Config, ref string) (string, error) {
	job := ""
	if ref != "" {
		jobs, err := c.scheduler.List(cfg)
		if err != nil {
			return "", err
		}
		found, err := server.Find(jobs, ref)
		if err != nil {
			return "", err
		}
		job = found.ID
	}
	book := c.scheduler.Incidents(cfg)
	listed := append(book.Of(job, true), closedOf(book, job)...)
	if len(listed) == 0 {
		return "No incidents.", nil
	}
	lines := []string{strs.Count(len(listed), "incident") + ", the open ones first:", ""}
	for _, i := range listed {
		lines = append(lines, incidentLine(i))
	}
	return strings.Join(append(lines, "", "/cron ack <incident> stops the failure reports for an incident."), "\n"), nil
}

// What a schedule means in plain English and its next three runs in the profile's zone, or what is wrong with it in words that name the
// field
func explain(cfg *config.Config, text string) (string, error) {
	loc := time.Local
	if z, err := cfg.Zone(); err == nil && z != nil {
		loc = z
	}
	schedule, err := server.ParseSchedule(text, time.Now().In(loc))
	if err != nil {
		return "", err
	}
	explained := server.Explain(schedule, loc, 3)
	lines := []string{explained.Meaning}
	if len(explained.Next) == 0 {
		lines = append(lines, "It has no run to come.")
	}
	for _, next := range explained.Next {
		lines = append(lines, "  "+next.Format("Mon 2 Jan 2006 15:04 MST"))
	}
	if explained.Note != "" {
		lines = append(lines, explained.Note)
	}
	return strings.Join(lines, "\n"), nil
}

// Incidents of the job that are no longer open, newest first, ten at most
func closedOf(book *incidents.Book, job string) []*incidents.Incident {
	var out []*incidents.Incident
	for _, i := range book.Of(job, false) {
		if !i.Open() && len(out) < 10 {
			out = append(out, i)
		}
	}
	return out
}

// One incident on a line: its id and state, its kind, how many failures since when, and its last error
func incidentLine(i *incidents.Incident) string {
	return fmt.Sprintf("%s, %s, %s: %s since %s, last %s. %s", i.ID, i.State, strings.ReplaceAll(i.Kind, "_", " "), strs.Count(i.Failures, "failure"),
		i.First.Local().Format(time.DateTime), i.Last.Local().Format(time.DateTime), strs.Full(strs.Line(i.Error)))
}
