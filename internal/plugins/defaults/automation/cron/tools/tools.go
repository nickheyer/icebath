package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	Name    = "cronjob"
	toolset = "cronjob"
)

type registrant struct {
	scheduler *server.Scheduler
}

func Register(registry *tools.Registry, scheduler *server.Scheduler) {
	registry.Register(registrant{scheduler: scheduler})
}

var actions = []string{"create", "list", "update", "pause", "resume", "remove", "run", "cancel", "note", "suggest"}

func str(description string) map[string]any { return tools.Property("string", description) }

func list(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:    Name,
		Toolset: toolset,
		Title:   "Jobs",
		About:   "Schedule prompts to run later or on a recurring schedule",
		Group:   "Planning",
		Icon:    tools.IconPlan,
		Subject: "action",
		Schema: tools.Schema("Schedule one-time or recurring tasks and manage existing jobs. create schedules a job from a prompt, "+
			"skills, or both. list shows existing jobs. update, pause, resume, and remove target a job by job_id (list first; never "+
			"guess an ID). run starts a job immediately in the background and returns at once; its result goes to the job's delivery target, and an "+
			"optional prompt adds one-time context. cancel stops an active run without removing its schedule. note sets or clears "+
			"(with an empty value) a key in the job's persistent notepad. suggest proposes a job for the user to accept or dismiss "+
			"when they did not ask to schedule one.\n\nA job runs in a fresh session without seeing this conversation unless "+
			"attach is true, so its prompt must be self-contained. Its final answer is delivered automatically, "+
			"and it cannot ask questions. Jobs use the main model unless the user requests another.",
			[]string{"action"},
			map[string]any{
				"action": map[string]any{"type": "string", "enum": actions,
					"description": "Operation to perform. create requires schedule and either prompt or skills."},
				"job_id": str("Job ID or name for update, pause, resume, remove, run, cancel, and note."),
				"prompt": str("For create and update: self-contained task prompt. For run: one-time context for this run only (not saved)."),
				"schedule": str("Required for create. Supports intervals (30m, every 2h, every hour), relative delays for one-time runs " +
					"(in 30m, in 2h), days and times (every monday 9am, weekdays at 9am, every day at 9am), 5- to 7-field cron expressions " +
					"(0 9 * * *, with optional seconds and year, names, wrapping ranges, steps, L, fri#2, L5, 15W, H for per-job hash offset, " +
					"R for per-run random), or ISO timestamps (2026-06-01T09:00:00). Check the returned schedule meaning and next_runs."),
				"name":   str("Human-readable name for the job."),
				"repeat": map[string]any{"type": "integer", "description": "Maximum number of runs. Defaults to 1 for one-time schedules and unlimited for recurring schedules."},
				"deliver": str("Delivery target: defaults to the creating session (delivered as a note). Other values: local (saved only), " +
					"notice (in-app notice), file:<path>, session:<id>, bot-chat (this profile's Bot Session), " +
					"bot-chat:<bot>, or github:<owner/repo#number> (PR comment). Combine targets with commas, such as origin,notice."),
				"failure_deliver": str("Delivery target used only for failures (same formats as deliver). Pass empty string on update to clear."),
				"skills":          list("Skills to load on each run, in order. Pass [] on update to clear."),
				"model":           str("Explicit model for the job; set only when requested by the user."),
				"provider":        str("Provider for the explicit model."),
				"speed": str("Provider speed tier, only when requested: normal, slow, fast, or ultrafast. " +
					"Pass empty string on update to reset to the jobs setting."),
				"pinned": map[string]any{"type": "boolean",
					"description": "For create and update only when requested: true locks the job to the current main model and provider " +
						"with no fallbacks; false tracks the main model again. Never set unprompted."},
				"paused": map[string]any{"type": "boolean",
					"description": "For create only: create the job paused until the user resumes it. Set this for proposed jobs the user should review first."},
				"paused_reason": str("For create with paused=true: reason shown to the user."),
				"until": str("For pause: automatic resume time (3h, 9am, tomorrow 9am, or 2026-12-02T09:00). For resume: future resume time, " +
					"or rerun time for a completed one-time job."),
				"catch_up": map[string]any{"type": "boolean",
					"description": "Missed runs while inactive: true runs once on startup, false skips them. Defaults to the jobs setting."},
				"grace": str("Late-start threshold before skipping a run (e.g., 10m). Defaults to a schedule-derived duration."),
				"limit": str("Maximum run duration (e.g., 30m). Pass empty string to remove the limit."),
				"attach": map[string]any{"type": "boolean",
					"description": "If true, reuse a single persistent session across runs so the user can view and reply to it."},
				"script": str("Script in the profile's scripts directory run before each execution; its output is passed to the agent. " +
					"Ending with {\"wakeAgent\": false} skips the run."),
				"interpreter": str("Interpreter used to execute script when not implied by extension (e.g., node)."),
				"no_agent": map[string]any{"type": "boolean",
					"description": "If true, skip the agent and deliver the script's output directly (empty output suppresses delivery)."},
				"monitor": str("Change detector (http/https URL or script) that wakes the agent only when output changes. " +
					"Pass empty string on update to clear."),
				"context_from": list("Job IDs to inject the latest answer from into each run. Pass [] on update to clear."),
				"continuity": map[string]any{"type": "boolean",
					"description": "If true, pass the job's own previous answer so each run continues from where it left off."},
				"enabled_toolsets": list("Allowed toolsets for the job (e.g., [\"web\", \"terminal\"]). Pass [] to disable all toolsets."),
				"workdir":          str("Absolute working directory for the job. Pass empty string on update to clear."),
				"timezone":         str("IANA timezone for the schedule (e.g., America/New_York). Pass empty string on update to clear."),
				"key":              str("For note: notepad entry key."),
				"value":            str("For note: notepad entry value (empty string deletes the key)."),
				"title":            str("For suggest: short title for the suggested job."),
				"description":      str("For suggest: one-sentence explanation of why the user might want this job."),
			}),
		Handler: tools.Bind(r.handle),
		Check: func(env *tools.Env) bool {
			return env.Config != nil && env.Config.GetBool(cronconfig.AgentScheduling)
		},
		Lacks: func(*tools.Env) string {
			return "Agent scheduling is disabled. Enable Agent under Jobs in /settings to allow scheduling jobs."
		},
		Effect: tools.Mutates,
		Search: tools.Rare,
		Summary: func(args map[string]any, content string, _, _ int) string {
			return "[" + Name + "] " + tools.SummaryText(args, "action", "?") + tools.SummaryFailure(content)
		},
	}}
}

type input struct {
	Action          string    `json:"action"`
	JobID           string    `json:"job_id"`
	Prompt          *string   `json:"prompt"`
	Schedule        *string   `json:"schedule"`
	Name            *string   `json:"name"`
	Repeat          *int      `json:"repeat"`
	Deliver         *string   `json:"deliver"`
	FailureDeliver  *string   `json:"failure_deliver"`
	Skills          *[]string `json:"skills"`
	Model           *string   `json:"model"`
	Provider        *string   `json:"provider"`
	Speed           *string   `json:"speed"`
	CatchUp         *bool     `json:"catch_up"`
	Grace           *string   `json:"grace"`
	Limit           *string   `json:"limit"`
	Attach          *bool     `json:"attach"`
	Script          *string   `json:"script"`
	Interpreter     *string   `json:"interpreter"`
	NoAgent         *bool     `json:"no_agent"`
	Monitor         *string   `json:"monitor"`
	ContextFrom     *[]string `json:"context_from"`
	Continuity      *bool     `json:"continuity"`
	EnabledToolsets *[]string `json:"enabled_toolsets"`
	Workdir         *string   `json:"workdir"`
	Timezone        *string   `json:"timezone"`
	Pinned          *bool     `json:"pinned"`
	Paused          *bool     `json:"paused"`
	PausedReason    *string   `json:"paused_reason"`
	Until           string    `json:"until"`
	Key             string    `json:"key"`
	Value           string    `json:"value"`
	Title           string    `json:"title"`
	Description     string    `json:"description"`
}

// untilOf parses an optional until timestamp in the profile's timezone.
func untilOf(cfg *config.Config, text string) (time.Time, error) {
	if strings.TrimSpace(text) == "" {
		return time.Time{}, nil
	}
	now := time.Now()
	if z, err := cfg.Zone(); err == nil && z != nil {
		now = now.In(z)
	}
	return server.ParseUntil(text, now)
}

// length parses a duration pointer field, distinguishing nil (omitted) from empty string (cleared).
func length(field string, text *string) (*time.Duration, error) {
	if text == nil {
		return nil, nil
	}
	if strings.TrimSpace(*text) == "" {
		var none time.Duration
		return &none, nil
	}
	parsed, ok := runner.Interval(*text)
	if !ok {
		return nil, fmt.Errorf("%s takes a duration such as 10m or 1h, not %q.", field, *text)
	}
	return &parsed, nil
}

// spec converts tool input into a scheduler Spec.
func (in input) spec(call *tools.Call, job *server.Job) (server.Spec, error) {
	spec := server.Spec{Name: in.Name, Prompt: in.Prompt, Schedule: in.Schedule, Repeat: in.Repeat, Deliver: in.Deliver,
		FailureDeliver: in.FailureDeliver, Skills: in.Skills, Model: in.Model, Provider: in.Provider, Script: in.Script,
		Interpreter: in.Interpreter, NoAgent: in.NoAgent, ContextFrom: in.ContextFrom, Toolsets: in.EnabledToolsets, Workdir: in.Workdir,
		Timezone: in.Timezone, Attach: in.Attach, Pinned: in.Pinned, Speed: in.Speed}
	if job == nil {
		spec.Paused, spec.PausedReason = in.Paused, in.PausedReason
	}
	if in.CatchUp != nil {
		word := server.CatchUpSkip
		if *in.CatchUp {
			word = server.CatchUpRun
		}
		spec.CatchUp = &word
	}
	var err error
	if spec.Grace, err = length("grace", in.Grace); err != nil {
		return spec, err
	}
	if spec.Limit, err = length("limit", in.Limit); err != nil {
		return spec, err
	}
	if in.Monitor != nil {
		address, script := server.Monitor(*in.Monitor)
		spec.MonitorURL, spec.MonitorScript = &address, &script
	}
	// Track external context jobs and self-continuity separately; mentioning "self" enables continuity.
	if in.ContextFrom != nil || in.Continuity != nil {
		var from []string
		continuity := false
		if job != nil {
			from, continuity = job.Reads(), job.Continuity()
		}
		if in.ContextFrom != nil {
			from = *in.ContextFrom
			continuity = continuity || slices.ContainsFunc(from, func(ref string) bool { return strings.EqualFold(strings.TrimSpace(ref), "self") })
		}
		if in.Continuity != nil {
			continuity = *in.Continuity
		}
		reading := server.Reading(from, continuity)
		spec.ContextFrom = &reading
	}
	if job == nil {
		spec.Origin = &runner.Origin{Session: call.SessionID}
	}
	return spec, nil
}

func (r registrant) handle(ctx context.Context, call *tools.Call, in input) (string, error) {
	cfg := call.Env.Config
	s := r.scheduler
	if tools.Scheduled(call.Env.Platform) && in.Action != "list" && in.Action != "note" {
		return tools.JSON(map[string]any{"error": "Scheduled job runs cannot manage other scheduled jobs.",
			"hint": "Complete the assigned task and return the result."}), nil
	}
	switch in.Action {
	case "list":
		jobs, err := s.List(cfg)
		if err != nil {
			return "", err
		}
		out := make([]map[string]any, 0, len(jobs))
		for _, job := range jobs {
			item := summary(cfg, job, s.Running(cfg, job.ID))
			if h := s.Holding(cfg, job); h != nil {
				item["held"] = h.Said()
			}
			out = append(out, item)
		}
		return tools.JSON(map[string]any{"jobs": out, "count": len(out)}), nil
	case "create":
		spec, err := in.spec(call, nil)
		if err != nil {
			return "", err
		}
		// Pause agent-created jobs for review when configured.
		if cfg.GetBool(cronconfig.AgentPaused) {
			paused := true
			spec.Paused = &paused
		}
		job, err := s.Create(ctx, cfg, spec)
		if err != nil {
			return "", err
		}
		message := fmt.Sprintf("Scheduled %q %s. Its results go to %s.", job.Title(), job.Schedule.Display, job.Deliver)
		if !job.Enabled {
			message = fmt.Sprintf("Created %q %s. Its results go to %s. %s", job.Title(), job.Schedule.Display, job.Deliver,
				pausing.CreatedNotice)
		}
		return tools.JSON(map[string]any{"success": true, "job": summary(cfg, job, false), "message": message}), nil
	case "update":
		jobs, err := s.List(cfg)
		if err != nil {
			return "", err
		}
		found, err := server.Find(jobs, in.JobID)
		if err != nil {
			return "", err
		}
		spec, err := in.spec(call, found)
		if err != nil {
			return "", err
		}
		job, err := s.Edit(ctx, cfg, found.ID, spec)
		if err != nil {
			return "", err
		}
		return tools.JSON(map[string]any{"success": true, "job": summary(cfg, job, s.Running(cfg, job.ID))}), nil
	case "pause":
		until, err := untilOf(cfg, in.Until)
		if err != nil {
			return "", err
		}
		job, err := s.PauseUntil(ctx, cfg, in.JobID, "Paused by the agent", until)
		return result(cfg, job, err, "Paused")
	case "resume":
		at, err := untilOf(cfg, in.Until)
		if err != nil {
			return "", err
		}
		job, err := s.ResumeAt(ctx, cfg, in.JobID, at)
		return result(cfg, job, err, "Resumed")
	case "remove":
		job, err := s.Remove(ctx, cfg, in.JobID)
		return result(cfg, job, err, "Removed")
	case "run":
		job, err := s.Job(ctx, cfg, in.JobID)
		if err != nil {
			return "", err
		}
		if err := s.Fire(ctx, cfg, job.ID, strs.Deref(in.Prompt)); err != nil {
			return "", err
		}
		return tools.JSON(map[string]any{"success": true, "name": job.Name, "message": "Job is running in the background. Its result will be sent to its delivery target; do not wait for it."}), nil
	case "cancel":
		job, err := s.Job(ctx, cfg, in.JobID)
		if err != nil {
			return "", err
		}
		return tools.JSON(map[string]any{"success": true, "name": job.Name, "stopped": s.Cancel(cfg, job.ID) > 0}), nil
	case "note":
		return note(ctx, s, cfg, in)
	case "suggest":
		g, err := s.Suggest(ctx, cfg, server.Suggestion{Title: cmp.Or(strings.TrimSpace(in.Title), strs.Deref(in.Name)),
			Description: in.Description, Schedule: strs.Deref(in.Schedule), Prompt: strs.Deref(in.Prompt), Name: strs.Deref(in.Name),
			Deliver: strs.Deref(in.Deliver)})
		if err != nil {
			return "", err
		}
		return tools.JSON(map[string]any{"success": true, "suggestion_id": g.ID, "name": g.Title, "message": "Suggestion added under Jobs for the user to accept or dismiss. Nothing is scheduled until accepted."}), nil
	}
	return "", fmt.Errorf("Unknown action %q. Valid actions: %s.", in.Action, strs.Or(actions))
}

func note(ctx context.Context, s *server.Scheduler, cfg *config.Config, in input) (string, error) {
	job, err := s.Job(ctx, cfg, in.JobID)
	if err != nil {
		return "", err
	}
	if err := s.Note(ctx, cfg, job.ID, in.Key, in.Value); err != nil {
		return "", err
	}
	return tools.JSON(map[string]any{"success": true, "name": job.Name}), nil
}

func result(cfg *config.Config, job *server.Job, err error, verb string) (string, error) {
	if err != nil {
		return "", err
	}
	return tools.JSON(map[string]any{"success": true, "message": fmt.Sprintf("%s %q.", verb, job.Title()),
		"job": summary(cfg, job, false)}), nil
}

// summary formats a Job for the cronjob tool JSON output.
func summary(cfg *config.Config, job *server.Job, running bool) map[string]any {
	explained := server.ExplainJob(cfg, job)
	next := make([]string, len(explained.Next))
	for i, at := range explained.Next {
		next[i] = at.Format(time.RFC3339)
	}
	out := map[string]any{"job_id": job.ID, "name": job.Title(), "schedule": job.Schedule.Display, "repeat": job.RepeatDisplay(),
		"deliver": job.Deliver, "state": job.Effective(), "enabled": job.Enabled,
		"prompt": job.Prompt, "schedule_meaning": explained.Meaning, "next_runs": next}
	if len(job.Skills) > 0 {
		out["skills"] = job.Skills
	}
	if !job.NextRunAt.IsZero() {
		out["next_run_at"] = job.NextRunAt.Format(time.RFC3339)
	}
	if !job.LastRunAt.IsZero() {
		out["last_run_at"], out["last_status"] = job.LastRunAt.Format(time.RFC3339), job.LastStatus
	}
	if job.LastError != "" {
		out["last_error"] = job.LastError
	}
	if job.LastDeliveryError != "" {
		out["last_delivery_error"] = job.LastDeliveryError
	}
	if job.Script != "" {
		out["script"] = job.Script
	}
	if job.MonitorURL != "" || job.MonitorScript != "" {
		out["monitor"] = job.MonitorURL + job.MonitorScript
	}
	if running {
		out["running"] = true
	}
	if job.Model != "" {
		out["model"] = job.Model
	}
	if job.Speed != "" {
		out["speed"] = job.Speed
	}
	// Include pin metadata when a custom model or provider is set.
	if pausing.Pinned(job.Provider, job.Model) {
		out["pinned"], out["provider"] = true, job.Provider
	}
	if !job.ResumeAt.IsZero() {
		out["resume_at"] = job.ResumeAt.Format(time.RFC3339)
	}
	if job.Attach {
		out["attach"] = true
	}
	if job.Limit > 0 {
		out["limit"] = strs.Span(job.Limit)
	}
	if job.PausedReason != "" {
		out["paused_reason"] = job.PausedReason
	}
	// Include pending retry or quota hold details when active.
	if job.Retry != nil {
		out["unreachable_retry"] = job.Retry.Said()
	}
	if !job.QuotaHoldUntil.IsZero() {
		out["quota_hold_until"] = job.QuotaHoldUntil.Format(time.RFC3339)
	}
	return out
}
