package config

// Settings each profile has for its own work on the board
const (
	Key = "kanban"
	// The agent may list, add, link and unblock tasks
	Tools = Key + ".tools"
	// A task made in a session or a chat app is followed there
	Follow = Key + ".follow"
	// A worker that stops before it handed its task back is sent back
	StopNudge = Key + ".stop_nudge"
	// Times a worker goes on in its session after a failure that may pass
	Recovery = Key + ".turn_recovery"
)

// Settings of how the shared board starts tasks, kept once for every profile
const (
	DispatchKey = "kanban_dispatch"
	Enabled     = DispatchKey + ".enabled"
	Interval    = DispatchKey + ".interval"
	Folder      = DispatchKey + ".folder"
	// Failed runs in a row before a task is blocked
	FailureLimit = DispatchKey + ".failure_limit"
	// Running tasks at most: on this computer, of one profile, started in one pass
	MaxInProgress = DispatchKey + ".max_in_progress"
	PerProfile    = DispatchKey + ".per_profile"
	MaxSpawn      = DispatchKey + ".max_spawn"
	// Profile of ready tasks nobody was given, and the profiles tasks may start as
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

// Settings of the warnings the board raises on tasks, kept once for every profile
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

// Helper tasks of the board
const (
	SpecifyTask   = "triage_specifier"
	DecomposeTask = "kanban_decomposer"
)
