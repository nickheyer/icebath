package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
			"skills, or both. list shows existing jobs. update, pause, resume, and remove target a job by job_id (list first and never "+
			"guess an ID). run starts a job immediately in the background and returns at once. Its result goes to the job's delivery target, and an "+
			"optional prompt adds one-time context. cancel stops an active run without removing its schedule. note sets, clears "+
			"(with an empty value) or renames (with from) a key in the job's persistent notepad. suggest proposes a job for the user to accept or dismiss "+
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
					"notice (an icebath notice), file:<path>, session:<id>, bot-chat (this profile's Bot Session), " +
					"bot-chat:<bot>, or github:<owner/repo#number> (PR comment). Combine targets with commas, such as origin,notice."),
				"failure_deliver": str("Delivery target used only for failures (same formats as deliver). Pass empty string on update to clear."),
				"skills":          list("Skills to load on each run, in order. Pass [] on update to clear."),
				"model":           str("Explicit model for the job. Set it only when the user asks for one."),
				"provider":        str("Provider for the explicit model."),
				"speed": str("Provider speed tier, only when requested: normal, slow, fast, or ultrafast. " +
					"Pass empty string on update to reset to the jobs setting."),
				"pinned": map[string]any{"type": "boolean",
					"description": "For create and update only when requested: true locks the job to the current main model and provider " +
						"with no fallbacks, and false tracks the main model again. Never set unprompted."},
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
				"script": str("Script in the profile's scripts directory run before each execution. Its output is passed to the agent. " +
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
				"value":            str("For note: notepad entry value (empty string deletes the key, or keeps the value when renaming)."),
				"from":             str("For note: existing key to rename to key in one step, keeping its value unless value is given."),
				"title":            str("For suggest: short title for the suggested job."),
				"description":      str("For suggest: one-sentence explanation of why the user might want this job."),
				"wrap": map[string]any{"type": "string", "enum": []string{server.WrapOn, server.WrapOff, server.WrapInherit},
					"description": "Whether delivered results start with the job name as a heading: on, off, or inherit to follow the jobs setting."},
				"mirror": map[string]any{"type": "string", "enum": []string{server.WrapOn, server.WrapOff, server.WrapInherit},
					"description": "Whether chats that receive the result also get it in their conversation, so the user can reply and you " +
						"have it in context: on for conversational jobs such as briefings, off for alerts, or inherit to follow each chat's " +
						"settings. Results sent to every chat at once never join a conversation."},
				"reason": str("For pause and cancel: short reason recorded on the job or the stopped run."),
				"include_disabled": map[string]any{"type": "boolean",
					"description": "For list: include paused and completed jobs. Defaults to true."},
				"triage": map[string]any{"type": "object", "description": "Scores the JSON items the job script prints against a rule with " +
					"the helper model and keeps only those at or above threshold. When none qualify the run stays quiet. Needs script. " +
					"Pass empty criteria on update to remove it.",
					"properties": map[string]any{
						"criteria":  str("Plain-language rule for which items matter."),
						"threshold": map[string]any{"type": "integer", "description": "Lowest score from 0 to 10 to keep. Defaults to 7."},
						"format": map[string]any{"type": "string", "enum": []string{server.TriageText, server.TriageJSON},
							"description": "Shape of the kept items. Defaults to text."},
					}},
			}),
		Handler: tools.Bind(r.handle),
		Returns: cronReturns(),
		Check: func(env *tools.Env) bool {
			return env.Config != nil && env.Config.GetBool(cronconfig.AgentScheduling)
		},
		Lacks: func(*tools.Env) string {
			return "Agent scheduling is disabled. Turn on Agent scheduling under Jobs in /settings to allow scheduling jobs."
		},
		Effect: tools.Mutates,
		Search: tools.Rare,
		Summary: func(args map[string]any, content string, _, _ int) string {
			return "[" + Name + "] " + tools.SummaryText(args, "action", "?") + tools.SummaryFailure(content)
		},
	}, {
		Name:    TriageName,
		Toolset: toolset,
		Title:   "Triage items",
		About:   "Score collected items against a rule and keep the ones that matter",
		Group:   "Planning",
		Icon:    tools.IconPlan,
		Schema: tools.Schema("Score a batch of collected items (emails, feed entries, alerts) against a plain-language rule with the "+
			"helper model, and return only the items scoring at or above threshold, each with its score and a short reason. "+
			"An empty result means nothing qualifies: in a scheduled job, answer with "+runner.Silent+" so nobody is notified. Give each "+
			"item a title, subject, summary or text field, and an id, url or message_id so it can be recognized.",
			[]string{"items", "criteria"},
			map[string]any{
				"items": map[string]any{"type": "array", "items": map[string]any{"type": "object"},
					"description": "Items to score, as objects."},
				"criteria":  str("Plain-language rule for which items matter."),
				"threshold": map[string]any{"type": "integer", "description": "Lowest score from 0 to 10 to keep. Defaults to 7."},
				"format": map[string]any{"type": "string", "enum": []string{server.TriageText, server.TriageJSON},
					"description": "Shape of the kept items. Defaults to text."},
			}),
		Handler: tools.Bind(r.triage),
		Returns: triageReturns(),
		Effect:  tools.ReadOnly,
		Search:  tools.Rare,
		Summary: func(args map[string]any, content string, _, _ int) string {
			return "[" + TriageName + "]" + tools.SummaryFailure(content)
		},
	}}
}

// TriageName is the tool that scores collected items against a rule.
const TriageName = server.TriageTool

type triageCall struct {
	Items     json.RawMessage `json:"items"`
	Criteria  string          `json:"criteria"`
	Threshold int             `json:"threshold"`
	Format    string          `json:"format"`
}

// triage scores the given items and returns the ones that matter, or a note that none qualify.
func (r registrant) triage(ctx context.Context, call *tools.Call, in triageCall) (string, error) {
	raw := strings.TrimSpace(string(in.Items))
	// Items sent as a JSON string holding the list are read the same way as the list itself.
	var quoted string
	if json.Unmarshal(in.Items, &quoted) == nil {
		raw = quoted
	}
	kept, err := r.scheduler.TriageItems(ctx, call.Env.Config, raw, server.Triage{Criteria: in.Criteria, Threshold: in.Threshold,
		Format: in.Format})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(kept) == "" {
		return tools.JSON(map[string]any{"kept": 0, "note": "No item meets the rule."}), nil
	}
	return kept, nil
}

type input struct {
	Action          string    `json:"action"`
	JobID           string    `json:"job_id"`
	Prompt          *string   `json:"prompt"`
	Schedule        *string   `json:"schedule"`
	Name            *string   `json:"name"`
	Repeat          *int      `json:"repeat"`
	Deliver         *targets  `json:"deliver"`
	FailureDeliver  *targets  `json:"failure_deliver"`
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
	From            string    `json:"from"`
	Value           string    `json:"value"`
	Title           string    `json:"title"`
	Description     string    `json:"description"`
	Wrap            *string   `json:"wrap"`
	Mirror          *string   `json:"mirror"`
	Reason          string    `json:"reason"`
	IncludeDisabled *bool     `json:"include_disabled"`
	Triage          *triage   `json:"triage"`
}

// targets reads a delivery target sent as a comma-separated string or, as some clients send it, as a list of targets.
type targets string

func (t *targets) UnmarshalJSON(data []byte) error {
	var list []string
	if json.Unmarshal(data, &list) == nil {
		*t = targets(strings.Join(strs.List(list), ","))
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return errors.New("A delivery target is a string such as origin, or a list of targets such as [\"origin\", \"notice\"].")
	}
	*t = targets(text)
	return nil
}

// triage is the scoring stage for a job script's JSON items.
type triage struct {
	Criteria  string `json:"criteria"`
	Threshold int    `json:"threshold"`
	Format    string `json:"format"`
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
func (in input) spec(ctx context.Context, s *server.Scheduler, call *tools.Call, job *server.Job) (server.Spec, error) {
	spec := server.Spec{Name: in.Name, Prompt: in.Prompt, Schedule: in.Schedule, Repeat: in.Repeat, Deliver: (*string)(in.Deliver),
		FailureDeliver: (*string)(in.FailureDeliver), Skills: in.Skills, Model: in.Model, Provider: in.Provider, Script: in.Script,
		Interpreter: in.Interpreter, NoAgent: in.NoAgent, ContextFrom: in.ContextFrom, Toolsets: in.EnabledToolsets, Workdir: in.Workdir,
		Timezone: in.Timezone, Attach: in.Attach, Pinned: in.Pinned, Speed: in.Speed, Wrap: in.Wrap, Mirror: in.Mirror}
	if job == nil {
		spec.Paused, spec.PausedReason = in.Paused, in.PausedReason
		// Jobs created from an app that files results into the inbox go there unless the agent named a target.
		noAgent := in.NoAgent != nil && *in.NoAgent
		spec.Deliver = s.InboxDefault(ctx, call.Env.Config, call.Env.Platform, call.SessionID, spec.Deliver, noAgent)
	} else if spec.Name != nil && strings.TrimSpace(*spec.Name) == "" {
		// A blank name on update is a no-op, so resending the whole schema with empty defaults keeps the name.
		spec.Name = nil
	}
	if in.Triage != nil {
		spec.Triage = &server.Triage{Criteria: in.Triage.Criteria, Threshold: in.Triage.Threshold, Format: in.Triage.Format}
	}
	// A chat user saving a job binds it to their limits in that chat, and a scheduled run's job keeps the limits of the job that runs it.
	spec.Author, spec.Place, spec.Asked = callerLimits(ctx, s, call)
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
	if tools.Scheduled(call.Env.Platform) {
		// A scheduled run's session ends with the run, so "origin" names the chat the creating job delivers to instead.
		spec.Deliver = s.CreatorDeliver(ctx, call.Env.Config, call.SessionID, spec.Deliver, job == nil)
		spec.FailureDeliver = s.CreatorDeliver(ctx, call.Env.Config, call.SessionID, spec.FailureDeliver, false)
		return spec, nil
	}
	if job == nil {
		spec.Origin = &runner.Origin{Session: call.SessionID}
	}
	return spec, nil
}

func (r registrant) handle(ctx context.Context, call *tools.Call, in input) (string, error) {
	cfg := call.Env.Config
	s := r.scheduler
	// A scheduled run manages jobs only when the profile lets the agent schedule. Otherwise a job could keep scheduling more of itself.
	if tools.Scheduled(call.Env.Platform) && in.Action != "list" && in.Action != "note" && !cfg.GetBool(cronconfig.AgentScheduling) {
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
			if in.IncludeDisabled != nil && !*in.IncludeDisabled && !job.Runnable() {
				continue
			}
			item := summary(cfg, job, s.Running(cfg, job.ID))
			if h := s.Holding(cfg, job); h != nil {
				item["held"] = h.Said()
			}
			out = append(out, item)
		}
		listed := map[string]any{"jobs": out, "count": len(out)}
		if len(out) > 0 && !s.Scheduled(cfg) {
			listed["warning"] = unserved(true)
		}
		return tools.JSON(listed), nil
	case "create":
		spec, err := in.spec(ctx, s, call, nil)
		if err != nil {
			return "", err
		}
		if err := readable(s, cfg, spec.ContextFrom); err != nil {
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
		if job.Deliver == runner.Local && strs.Deref((*string)(in.Deliver)) != runner.Local {
			message += " " + localOnly
		}
		created := map[string]any{"success": true, "job": summary(cfg, job, false), "message": message}
		if notes := guidance(s, cfg, job, in.Deliver); len(notes) > 0 {
			created["guidance"] = notes
		}
		if !s.Scheduled(cfg) {
			created["warning"] = unserved(false)
		}
		return tools.JSON(created), nil
	case "update":
		jobs, err := s.List(cfg)
		if err != nil {
			return "", err
		}
		found, err := server.Find(jobs, in.JobID)
		if err != nil {
			return "", err
		}
		spec, err := in.spec(ctx, s, call, found)
		if err != nil {
			return "", err
		}
		if err := readable(s, cfg, spec.ContextFrom); err != nil {
			return "", err
		}
		job, err := s.Edit(forChat(ctx, s, call), cfg, found.ID, spec)
		if err != nil {
			return "", err
		}
		updated := map[string]any{"success": true, "job": summary(cfg, job, s.Running(cfg, job.ID))}
		if notes := guidance(s, cfg, job, in.Deliver); len(notes) > 0 {
			updated["guidance"] = notes
		}
		return tools.JSON(updated), nil
	case "pause":
		until, err := untilOf(cfg, in.Until)
		if err != nil {
			return "", err
		}
		job, err := s.PauseUntil(ctx, cfg, in.JobID, strs.Filled(in.Reason, "Paused by the agent"), until)
		return result(cfg, job, err, "Paused")
	case "resume":
		at, err := untilOf(cfg, in.Until)
		if err != nil {
			return "", err
		}
		job, err := s.ResumeAt(ctx, cfg, in.JobID, at)
		return result(cfg, job, err, "Resumed")
	case "remove":
		// A job's own run that removes it, once its work is done, finishes and still delivers its result.
		job, err := s.RemoveFrom(ctx, cfg, in.JobID, call.SessionID)
		return result(cfg, job, err, "Removed")
	case "run":
		job, err := s.Job(ctx, cfg, in.JobID)
		if err != nil {
			return "", err
		}
		// One-time context from a chat user or a scheduled job they created binds this run to their limits in that chat, as a job they made
		// would be.
		author, place, asked := callerLimits(ctx, s, call)
		err = s.FireReporting(forChat(ctx, s, call), cfg, job.ID, strs.Deref(in.Prompt), call.SessionID, author, place, asked)
		if err != nil && !errors.Is(err, server.Queued) {
			return "", err
		}
		message := "Job is running in the background. Its result goes to its delivery target, and a short report of how it went is " +
			"added to this chat when it finishes. Do not wait or poll, and carry on."
		switch {
		case err != nil && call.SessionID != "":
			message = "Job is already running, so this run is queued and starts as soon as the current run ends. Its result goes to " +
				"its delivery target, and a short report of how it went is added to this chat when it finishes. Do not wait or poll, and " +
				"carry on."
		case err != nil:
			message = "Job is already running, so this run is queued and starts as soon as the current run ends. Its result will be " +
				"sent to its delivery target, so do not wait for it."
		case call.SessionID == "":
			message = "Job is running in the background. Its result will be sent to its delivery target, so do not wait for it."
		}
		return tools.JSON(map[string]any{"success": true, "name": job.Name, "message": message}), nil
	case "cancel":
		// The same stop as /cron stop: a queued run-now is dropped, runs stop in any icebath process, and waiting deliveries are dropped.
		stopped, err := s.Stop(cfg, in.JobID, in.Reason)
		if err != nil {
			return "", err
		}
		return tools.JSON(map[string]any{"success": true, "name": stopped.Job.Title(), "stopped": len(stopped.Runs) > 0 || stopped.Dequeued,
			"message": stopped.Message()}), nil
	case "note":
		return note(ctx, s, cfg, call, in)
	case "suggest":
		g, err := s.Suggest(ctx, cfg, server.Suggestion{Title: cmp.Or(strings.TrimSpace(in.Title), strs.Deref(in.Name)),
			Description: in.Description, Schedule: strs.Deref(in.Schedule), Prompt: strs.Deref(in.Prompt), Name: strs.Deref(in.Name),
			Deliver: strs.Deref((*string)(in.Deliver))})
		if err != nil {
			return "", err
		}
		return tools.JSON(map[string]any{"success": true, "suggestion_id": g.ID, "name": g.Title,
			"message": "Suggestion added for the user to accept or dismiss with /suggestions. Nothing is scheduled until accepted."}), nil
	}
	return "", fmt.Errorf("Unknown action %q. Valid actions: %s.", in.Action, strs.Or(actions))
}

// callerLimits returns the chat user and chat app tool surface that bind jobs or runs started from call, or nil for a local caller,
// and the session of the chat that decides whether that user may still start runs: the caller's own chat, or for a scheduled run the
// chat of the user it acts for.
func callerLimits(ctx context.Context, s *server.Scheduler, call *tools.Call) (creator *tools.Author, place, asked string) {
	switch author := call.Env.Author; {
	case tools.Scheduled(call.Env.Platform):
		return s.CreatorLimits(ctx, call.Env.Config, call.SessionID)
	case author.ID != "":
		return &author, call.Env.Platform, call.SessionID
	}
	return nil, "", ""
}

// agentForChat is why the agent, acting for a chat user, may not steer a job that changes files without asking toward what a chat asked.
const agentForChat = "The agent cannot change this job on behalf of a chat user. Update it from your icebath client, or use /cron in a " +
	"direct chat with the bot."

// forChat attaches agentForChat to ctx when the agent invokes a tool on behalf of a chat user (live or via a scheduled job),
// since tool calls do not carry the chat user's interactive standing. Local callers keep ctx unchanged.
func forChat(ctx context.Context, s *server.Scheduler, call *tools.Call) context.Context {
	if creator, _, _ := callerLimits(ctx, s, call); creator != nil {
		return tools.WithGuard(ctx, agentForChat)
	}
	return ctx
}

// readable checks that every job a context list reads from exists, so a typo fails the create or update instead of every run.
func readable(s *server.Scheduler, cfg *config.Config, from *[]string) error {
	if from == nil {
		return nil
	}
	jobs, err := s.List(cfg)
	if err != nil {
		return err
	}
	for _, ref := range *from {
		if ref = strings.TrimSpace(ref); ref == "" || strings.EqualFold(ref, "self") {
			continue
		}
		if _, err := server.Find(jobs, ref); err != nil {
			return fmt.Errorf("context_from names %q, which does not match one job: %s", ref, strs.Full(err.Error()))
		}
	}
	return nil
}

// localOnly tells the agent that a job delivers nowhere, so it does not promise the user a delivery that never happens.
const localOnly = "This job only saves its output on this computer: nobody is told when it runs. Set deliver to origin, notice, a chat " +
	"or the inbox if the user expects to hear from it."

// unserved warns the agent that no icebath runs this profile's schedules, so saved jobs will not fire yet.
func unserved(plural bool) string {
	return server.Unserved(plural) + " Tell the user it is scheduled but not active yet."
}

// guidance explains how the job's mode and the delivery targets the call named behave, once, in the create and update responses rather
// than in the schema.
func guidance(s *server.Scheduler, cfg *config.Config, job *server.Job, asked *targets) []string {
	var notes []string
	if job.MonitorScript != "" || job.MonitorURL != "" {
		notes = append(notes, "Monitor mode: the source runs first on each run and its output is compared byte for byte. Unchanged output "+
			"skips the agent, and changed output adds the change to the prompt. The first run always runs as the baseline, so the source "+
			"must print stable output without timestamps or random ordering.")
	}
	if job.NoAgent {
		notes = append(notes, "Agentless mode: the script output is delivered as is, and empty output sends nothing, so the script should "+
			"stay quiet when there is nothing to report. A failing exit or a timeout sends a failure alert. Prompt and skills are ignored.")
	}
	if job.Triage != nil {
		notes = append(notes, fmt.Sprintf("Triage: the script must print a JSON list of items or an object with an items list. The helper "+
			"model scores them against the rule and keeps only items scoring %d or more. When none qualify the run stays quiet.",
			job.Triage.Threshold))
	}
	if strings.EqualFold(job.Deliver, server.Inbox) {
		notes = append(notes, "Inbox delivery: each run's own session is filed into the profile inbox as an unread result.")
	}
	if asked != nil {
		notes = append(notes, s.DeliverNotes(cfg, string(*asked))...)
	}
	return notes
}

// note sets, removes or renames a key in a job's notepad. A job keeps its notepad from its own runs. The agent writing the notepad of
// another job on behalf of a chat user steers that job as an edit of its prompt would, so it carries agentForChat (forChat).
func note(ctx context.Context, s *server.Scheduler, cfg *config.Config, call *tools.Call, in input) (string, error) {
	job, err := s.Job(ctx, cfg, in.JobID)
	if err != nil {
		return "", err
	}
	if !tools.Scheduled(call.Env.Platform) || s.JobOf(ctx, cfg, call.SessionID) != job.ID {
		ctx = forChat(ctx, s, call)
	}
	if from := strings.TrimSpace(in.From); from != "" {
		err = s.Rename(ctx, cfg, job.ID, from, in.Key, in.Value)
	} else {
		err = s.Note(ctx, cfg, job.ID, in.Key, in.Value)
	}
	if err != nil {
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
	if wrap := job.WrapWord(); wrap != "" {
		out["wrap"] = wrap
	}
	if mirror := job.MirrorWord(); mirror != "" {
		out["mirror"] = mirror
	}
	if job.Triage != nil {
		out["triage"] = map[string]any{"criteria": job.Triage.Criteria, "threshold": job.Triage.Threshold, "format": job.Triage.Format}
	}
	if job.LastFireError != "" {
		out["last_fire_error"] = job.LastFireError
	}
	// The remaining settings are listed only when the job sets them, so the agent can tell what an update would change.
	if job.FailureDeliver != "" {
		out["failure_deliver"] = job.FailureDeliver
	}
	if !job.PausedAt.IsZero() && !job.Enabled {
		out["paused_at"] = job.PausedAt.Format(time.RFC3339)
	}
	if job.NoAgent {
		out["no_agent"] = true
	}
	if job.Interpreter != "" {
		out["interpreter"] = job.Interpreter
	}
	if job.Workdir != "" {
		out["workdir"] = job.Workdir
	}
	if job.Timezone != "" {
		out["timezone"] = job.Timezone
	}
	if job.ReasoningEffort != "" {
		out["reasoning_effort"] = job.ReasoningEffort
	}
	if job.EnabledToolsets != nil {
		out["enabled_toolsets"] = *job.EnabledToolsets
	}
	if reads := job.Reads(); len(reads) > 0 {
		out["context_from"] = reads
	}
	if job.Continuity() {
		out["continuity"] = true
	}
	if word := job.CatchUpWord(); word != "" {
		out["catch_up"] = word == server.CatchUpRun
	}
	if job.Grace > 0 {
		out["grace"] = strs.Span(job.Grace)
	}
	if !job.Queued.IsZero() {
		out["queued_run"] = job.Queued.Format(time.RFC3339)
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

// jobReturns is the shape of a scheduled job as summary writes it.
func jobReturns() map[string]any {
	at := func(description string) map[string]any {
		return map[string]any{"type": "string", "format": "date-time", "description": description}
	}
	flag := func(description string) map[string]any { return tools.Property("boolean", description) }
	return tools.Returned("A scheduled job.", []string{"job_id", "name", "schedule", "repeat", "deliver", "state", "enabled", "prompt",
		"schedule_meaning", "next_runs"}, map[string]any{
		"job_id":              str("ID of the job."),
		"name":                str("Name of the job."),
		"schedule":            str("When it runs, as written."),
		"repeat":              str("How many times it runs: forever, or the runs left."),
		"deliver":             str("Where its results go."),
		"state":               str("State of the job, such as scheduled, paused or completed."),
		"enabled":             flag("True when it runs on its schedule."),
		"prompt":              str("What each run is asked to do."),
		"schedule_meaning":    str("The schedule in words."),
		"next_runs":           map[string]any{"type": "array", "items": at("A coming run."), "description": "The next times it runs."},
		"skills":              list("Skills each run loads."),
		"next_run_at":         at("When it runs next."),
		"last_run_at":         at("When it last ran."),
		"last_status":         str("How its last run ended."),
		"last_error":          str("Why its last run failed."),
		"last_delivery_error": str("Why the result of its last run could not be delivered."),
		"last_fire_error":     str("Why its last start failed."),
		"script":              str("Script that runs before the agent."),
		"monitor":             str("Address or script it watches for changes."),
		"running":             flag("True while it runs."),
		"model":               str("Model it runs on."),
		"provider":            str("Service of its model, when the model is pinned."),
		"pinned":              flag("True when the job keeps its own model."),
		"speed":               str("Speed tier of its model: normal, slow, fast or ultrafast."),
		"resume_at":           at("When a paused job resumes."),
		"paused_at":           at("When it was paused."),
		"paused_reason":       str("Why it was paused."),
		"attach":              flag("True when every run continues one session kept across runs."),
		"limit":               str("Longest a run may take."),
		"wrap":                str("on or off: whether its delivered results get a heading, when the job sets it."),
		"mirror":              str("on or off: whether chats that get its results also get them in their conversation, when the job sets it."),
		"triage": tools.Returned("Rule the items its script prints are scored against.", []string{"criteria", "threshold", "format"},
			map[string]any{"criteria": str("The rule."), "threshold": tools.Property("integer", "Lowest score kept."),
				"format": str("Shape of the kept items: text or json.")}),
		"failure_deliver":   str("Where a failed run is reported."),
		"no_agent":          flag("True when only its script runs, without the agent."),
		"interpreter":       str("Interpreter of its script."),
		"workdir":           str("Folder it runs in."),
		"timezone":          str("Time zone of its schedule."),
		"reasoning_effort":  str("Reasoning effort of its runs."),
		"enabled_toolsets":  list("Toolsets its runs may use."),
		"context_from":      list("Jobs whose last results its runs read."),
		"continuity":        flag("True when each run reads the answer of the run before."),
		"catch_up":          flag("True when a missed run runs late, false when it is skipped."),
		"grace":             str("How late a run may still start."),
		"queued_run":        at("When a run asked for while the job was running was queued."),
		"unreachable_retry": str("When a run that could not reach its service is tried again."),
		"quota_hold_until":  at("When a run held back by a usage limit may start."),
	})
}

// cronReturns is the shape of a cronjob result: the jobs listed, the job made or changed, or what an action did.
func cronReturns() map[string]any {
	return tools.Returned("", nil, map[string]any{
		"jobs":          map[string]any{"type": "array", "items": jobReturns(), "description": "The jobs, for the list action."},
		"count":         tools.Property("integer", "Number of jobs listed."),
		"success":       tools.Property("boolean", "True when the action was done."),
		"job":           jobReturns(),
		"message":       str("What the action did."),
		"guidance":      list("How the job's mode and delivery targets behave."),
		"warning":       str("Why the jobs do not run yet."),
		"name":          str("Name of the job acted on."),
		"stopped":       tools.Property("boolean", "True when a running job was stopped."),
		"suggestion_id": str("ID of a job suggested to the person."),
		"error":         str("Why the action was refused."),
		"hint":          str("What to do instead."),
	})
}

// triageReturns is the shape of a triage_items result: a note that no item meets the rule, or the kept items in the json format. The
// text format is not JSON.
func triageReturns() map[string]any {
	return map[string]any{"anyOf": []any{
		tools.Returned("No item meets the rule.", []string{"kept", "note"}, map[string]any{
			"kept": tools.Property("integer", "Items kept: none."),
			"note": str("Why none was kept."),
		}),
		map[string]any{"type": "array", "items": tools.Shape(server.Scored{}), "description": "The items that meet the rule, with their scores."},
	}}
}
