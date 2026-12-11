package config

// Profile-scoped settings for kanban board interactions.
const (
	Key = "kanban"
	// Allow the agent to list, add, link, and unblock tasks.
	Tools = Key + ".tools"
	// Subscribe the originating session or chat to task updates.
	Follow = Key + ".follow"
	// Resume workers that stop before returning their task.
	StopNudge = Key + ".stop_nudge"
	// Retry limit in the same worker session after transient failures.
	Recovery = Key + ".turn_recovery"
)

// Global dispatch settings shared across all profiles.
const (
	DispatchKey = "kanban_dispatch"
	Enabled     = DispatchKey + ".enabled"
	Interval    = DispatchKey + ".interval"
	Folder      = DispatchKey + ".folder"
	// Consecutive failed runs before blocking a task.
	FailureLimit = DispatchKey + ".failure_limit"
	// Concurrency limits: global, per profile, and per scheduling pass.
	MaxInProgress = DispatchKey + ".max_in_progress"
	PerProfile    = DispatchKey + ".per_profile"
	MaxSpawn      = DispatchKey + ".max_spawn"
	// Fallback assignee for unassigned tasks and allowed worker profiles.
	DefaultAssignee  = DispatchKey + ".default_assignee"
	Profiles         = DispatchKey + ".profiles"
	Review           = DispatchKey + ".review"
	Cooldown         = DispatchKey + ".rate_limit_cooldown"
	StaleTimeout     = DispatchKey + ".stale_timeout"
	Reconcile        = DispatchKey + ".reconcile"
	BusyTimeout      = DispatchKey + ".busy_timeout"
	LogSize          = DispatchKey + ".log_size"
	LogCopies        = DispatchKey + ".log_copies"
	Decompose        = DispatchKey + ".auto_decompose"
	DecomposePerPass = DispatchKey + ".decompose_per_pass"
	Promote          = DispatchKey + ".auto_promote"
	Planner          = DispatchKey + ".planner"
	Notify           = DispatchKey + ".notify"
	Retention        = DispatchKey + ".follow_retention"
)

// Global health warning thresholds shared across all profiles.
const (
	HealthKey   = "kanban_health"
	Failures    = HealthKey + ".failures"
	Crashes     = HealthKey + ".crashes"
	BlockedFor  = HealthKey + ".blocked"
	Cycles      = HealthKey + ".cycles"
	CycleWindow = HealthKey + ".cycle_window"
	Stranded    = HealthKey + ".stranded"
	Lost        = HealthKey + ".lost"
)

// Background helper task identifiers.
const (
	SpecifyTask   = "triage_specifier"
	DecomposeTask = "kanban_decomposer"
	EstimateTask  = "kanban_estimator"
)
