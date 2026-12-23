package config

import "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"

const (
	Key = "cron"
	// Allow the agent to schedule jobs via the cronjob tool, and start agent-created jobs paused pending approval.
	AgentScheduling = Key + ".allow_agent_scheduling"
	AgentPaused     = Key + ".agent_jobs_paused"
	// Run missed scheduled executions once when icebath restarts.
	CatchUp = Key + ".catch_up_missed"
	// Maximum delay before the built-in clock skips a late run to the next occurrence.
	Grace = Key + ".grace"
	// Misfire grace window before icebath fires a run missed by an external scheduler (0 disables fallback).
	Misfire = Key + ".misfire_grace"
	// Retention duration for completed one-time jobs in listings.
	Retention = Key + ".completed_retention"
	// Number of saved run outputs retained per job.
	Outputs = Key + ".output_retention"
	// Consecutive failure threshold for user alerts and minimum interval between repeat alerts.
	Nudge       = Key + ".failure_nudge_threshold"
	RepeatAlert = Key + ".failure_repeat_alert"
	// Prepend a job name heading to delivered results.
	Wrap = Key + ".wrap_response"
	// Default model and provider for jobs without explicit overrides (falls back to the main model).
	Model    = Key + ".model"
	Provider = Key + ".model_provider"
	// Default provider processing speed for jobs (normal, slow, fast, or ultrafast).
	Speed = Key + ".speed"
	// Maximum execution duration for job pre-run scripts.
	Script = Key + ".script_timeout"
	// Scheduler polling interval for due jobs.
	Tick = Key + ".tick"
	// Verify required skills and toolsets before running a job.
	Preflight = Key + ".preflight"
	// Scheduler source controlling job timing (the built-in clock or an external scheduler name).
	Scheduler = Key + ".scheduler"
	// Retry unreachable model errors after 5, 15, and 30 minutes before the next scheduled run.
	RetryUnreachable = Key + ".retry_unreachable"
	// Surfaces whose agent-created jobs without a delivery target file their results into the inbox instead of the creating chat.
	InboxSurfaces = Key + ".inbox_surfaces"
)

// Builtin is the built-in scheduler clock name used when Scheduler does not specify an external clock.
const Builtin = clocks.Builtin
