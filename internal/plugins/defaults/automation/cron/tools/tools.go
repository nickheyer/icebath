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
		About:   "Schedule prompts the agent runs later or again and again",
		Group:   "Planning",
		Icon:    tools.IconPlan,
		Subject: "action",
		Schema: tools.Schema("Schedule tasks the agent runs later, once or again and again, and manage them. create schedules a job from a "+
			"prompt, skills or both. list shows the jobs. update, pause, resume and remove manage one job by job_id, so list first and never "+
			"guess an id. run starts a job now in the background and returns immediately. Its result goes to the job's delivery target, and an "+
			"optional prompt adds context for only that run. cancel stops a job's active run and keeps its schedule. note sets a key in "+
			"the job's notepad for its later runs, and an empty value removes it. suggest offers the user a job to accept or dismiss, for "+
			"when they did not ask to schedule anything.\n\nA job runs in a fresh session that can't see this session, unless "+
			"attach keeps one session for it, so its prompt must say everything the job needs. Its final answer is what gets delivered, "+
			"and it can't ask questions. Jobs run on the main model unless the user asks for another.",
			[]string{"action"},
			map[string]any{
				"action": map[string]any{"type": "string", "enum": actions,
					"description": "What to do. create needs schedule, and prompt or skills."},
				"job_id": str("For update, pause, resume, remove, run, cancel and note: the job's id or name."),
				"prompt": str("For create and update: the full prompt, saying everything the job needs. For run: context for only that run, " +
					"never saved."),
				"schedule": str("Needed by create. A length for every so often, such as 30m, every 2h or every hour. In and a length for " +
					"once after a while, such as in 30m or in 2h, which is what remind me in N minutes needs, so never work out a time for it. " +
					"Days and a time, such as every monday 9am, weekdays at 9am or every day at 9am. A cron expression of minute hour day " +
					"month weekday, such as 0 9 * * *, with seconds as a sixth field and a year as a seventh. It takes names, ranges that " +
					"wrap, steps, L for the last day, fri#2 or L5 for the second or last Friday, 15W for the weekday nearest the 15th, H for " +
					"a value that stays with the job so many jobs don't fire at once, and R for one drawn each run. Or a time for once, " +
					"such as 2026-06-01T09:00:00. The result says what the schedule means and its next runs, so check them."),
				"name":   str("A name for the job a user reads."),
				"repeat": map[string]any{"type": "integer", "description": "How many runs it makes. Left out, once for a one-time schedule and no end for the rest."},
				"deliver": str("Where the result goes. Default: the session that created this job, where a note is read when the session is opened and by " +
					"its next reply. Otherwise local (saved only), notice (a notice in the app), file:<path> (added to a file), session:<id> " +
					"(a session in this profile), bot-chat (this profile's Bot Session, and its bot reviews the result and acts on it), " +
					"bot-chat:<bot> (another local bot's Bot Session) or github:<owner/repo#number> (a comment on a pull " +
					"request). Join several with commas, such as origin,notice."),
				"failure_deliver": str("Where only failures go, in the same forms as deliver. On update, an empty value clears it."),
				"skills":          list("Skills to load in each run, in order. On update, [] clears them."),
				"model":           str("A model for the job, only when the user asks for one."),
				"provider":        str("The model's provider."),
				"speed": str("The provider speed for the job's runs, only when the user asks for one: normal, slow (cheaper, for work " +
					"that can wait), fast or ultrafast. On update, an empty value resets it to the jobs settings."),
				"pinned": map[string]any{"type": "boolean",
					"description": "For create and update. Only when the user asks to pin or unpin the job's model: true locks the job to the " +
						"current main model and provider, so later main model changes do not affect it, and it never falls " +
						"back to other models. false lets it follow the main model again. Never set it on your own."},
				"paused": map[string]any{"type": "boolean",
					"description": "For create alone: make the job paused, so it runs only once the user resumes it. Set it for a job you " +
						"propose rather than one the user asked for, so they look at it first."},
				"paused_reason": str("For create, with paused: why it waits, which the user reads."),
				"until": str("For pause: when it resumes automatically, such as 3h, 9am, tomorrow 9am or 2026-12-02T09:00. For resume: a " +
					"time to resume at instead of now, or for a one-time job that ran, when to run it once more."),
				"catch_up": map[string]any{"type": "boolean",
					"description": "Runs missed while icebath was off: true runs one of them on return, false skips them. Default: the jobs setting."},
				"grace": str("How late a run may still start before it is skipped, such as 10m. Default: calculated from the schedule."),
				"limit": str("Time limit for a run, such as 30m. An empty value removes the limit."),
				"attach": map[string]any{"type": "boolean",
					"description": "True keeps one session for the job: each run continues in it and sees earlier runs, and the user can open and answer it."},
				"script": str("A script in the profile's scripts folder run before each run, whose output the agent is given. A last line " +
					"of {\"wakeAgent\": false} skips the run."),
				"interpreter": str("The program that runs the script when its name does not say, such as node."),
				"no_agent": map[string]any{"type": "boolean",
					"description": "True skips the model: the script's output is the result, and empty output sends nothing."},
				"monitor": str("A change detector that wakes the agent, an http or https address or a script. Output the same as the last " +
					"run's skips the run, and changed output wakes the agent with the changes. On update, an empty value clears it."),
				"context_from": list("Jobs whose last answer each run is given, which chains jobs. On update, [] clears them."),
				"continuity": map[string]any{"type": "boolean",
					"description": "True gives each run the job's own last answer, so it skips what it already reported and continues where it left off."},
				"enabled_toolsets": list("The toolsets for the job's agent, such as [\"web\", \"terminal\"]. [] turns all toolsets off."),
				"workdir":          str("A full path the job runs in, its project's files and tools taken from there. On update, an empty value clears it."),
				"timezone":         str("The schedule's time zone, such as America/New_York. On update, an empty value clears it."),
				"key":              str("For note: the note's key."),
				"value":            str("For note: its value, an empty one removing the key."),
				"title":            str("For suggest: what the suggestion is called."),
				"description":      str("For suggest: why the user may want it, in one sentence."),
			}),
		Handler: tools.Bind(r.handle),
		Check: func(env *tools.Env) bool {
			return env.Config != nil && env.Config.GetBool(cronconfig.AgentScheduling)
		},
		Lacks: func(*tools.Env) string {
			return "It is off. Turn on Agent under Jobs in /settings to let the agent schedule jobs."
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

// The moment the until field means, read in the profile's zone. Zero for an empty one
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

// Length of time a field of the input gives, none for an empty one. nil when the field is left out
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
		return nil, fmt.Errorf("%s takes a length of time such as 10m or 1h, not %q.", field, *text)
	}
	return &parsed, nil
}

// The spec the input gives, the origin the session the call is made in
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
	// The jobs it reads and whether it reads its own last answer are kept apart, so changing one keeps the other. Self among the jobs named
	// turns continuity on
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
		return tools.JSON(map[string]any{"error": "A scheduled job's run can't manage scheduled jobs.",
			"hint": "Do the job's task and give its result."}), nil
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
		// A user may have every job the agent makes wait for them, made paused with alpha's reason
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
		return tools.JSON(map[string]any{"success": true, "name": job.Name, "message": "The job is running in the background. Its result " +
			"goes where the job delivers, so do not wait or look for it."}), nil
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
		return tools.JSON(map[string]any{"success": true, "suggestion_id": g.ID, "name": g.Title, "message": "The user sees the suggestion " +
			"under Jobs and can take or dismiss it. Nothing is scheduled until they take it."}), nil
	}
	return "", fmt.Errorf("There is no action %q. Use one of %s.", in.Action, strs.Or(actions))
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

// The job as the agent reads it, with what its schedule means in plain English and its next three runs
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
	// Pinned while it names its own model or provider, alpha's rule. And paused until a time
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
	// A run again its model could not be reached for, and a run made up once a provider's limit lifts, which its next run is meanwhile
	if job.Retry != nil {
		out["unreachable_retry"] = job.Retry.Said()
	}
	if !job.QuotaHoldUntil.IsZero() {
		out["quota_hold_until"] = job.QuotaHoldUntil.Format(time.RFC3339)
	}
	return out
}
