package config

import "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"

const (
	Key = "cron"
	// The agent may schedule jobs with the cronjob tool; and every job it makes starts paused, waiting for a person
	AgentScheduling = Key + ".allow_agent_scheduling"
	AgentPaused     = Key + ".agent_jobs_paused"
	// Runs missed while icebath was off run once on its return
	CatchUp = Key + ".catch_up_missed"
	// How late a run of this icebath's own clock may still start, beyond which it is skipped to the next
	Grace = Key + ".grace"
	// How long an outside scheduler may leave a run unfired before this icebath fires it, alpha's misfire grace; zero for never
	Misfire = Key + ".misfire_grace"
	// How long a finished one-time job stays listed
	Retention = Key + ".completed_retention"
	// Outputs of runs kept for each job
	Outputs = Key + ".output_retention"
	// Failures in a row after which the person is told to look at the job, and the least time between two such alerts
	Nudge       = Key + ".failure_nudge_threshold"
	RepeatAlert = Key + ".failure_repeat_alert"
	// Results carry a heading naming the job
	Wrap = Key + ".wrap_response"
	// Model and provider of jobs that name none, the main model's when empty
	Model    = Key + ".model"
	Provider = Key + ".model_provider"
	// How fast the provider serves the runs of jobs that name no speed: normal, slow, fast or ultrafast
	Speed = Key + ".speed"
	// Longest a job's script may run
	Script = Key + ".script_timeout"
	// How often the scheduler looks for jobs due
	Tick = Key + ".tick"
	// What a job needs, its skills and toolsets, is checked before it runs
	Preflight = Key + ".preflight"
	// What decides when the jobs run: the clock of this icebath, or an outside scheduler by its name
	Scheduler = Key + ".scheduler"
	// A run that could not reach its model before the model answered runs again 5, 15 and 30 minutes later, never past the next run
	RetryUnreachable = Key + ".retry_unreachable"
)

// Name of the clock of this icebath, which decides when the jobs run unless Scheduler names another
const Builtin = clocks.Builtin
