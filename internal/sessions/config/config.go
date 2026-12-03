package config

const (
	Key   = "sessions"
	Store = Key + ".store"
	// Deletes old sessions when the server starts, and how old they must be
	AutoPrune     = Key + ".auto_prune"
	RetentionDays = Key + ".retention_days"
	// When the question about a low disk may be asked again, after a person put it off
	PruneAsk = Key + ".auto_prune_ask_after"
	// Least time between automatic archive or cleanup runs
	MinIntervalHours = Key + ".min_interval_hours"
	VacuumAfterPrune = Key + ".vacuum_after_prune"
	// Least time between compactions of the store
	MinVacuumIntervalDays = Key + ".min_vacuum_interval_days"
	AutoArchive           = Key + ".auto_archive"
	AutoArchiveDays       = Key + ".auto_archive_days"
	// How long a session keeps running after its last window went away, and how long after a reply with no window watching
	KeptAfterWindow   = Key + ".kept_after_window_s"
	KeptAfterReply    = Key + ".kept_after_reply_s"
	MaxExportMessages = Key + ".max_export_messages"
	MaxResumeMessages = Key + ".max_resume_messages"
	ShowSubagents     = Key + ".show_subagents"
	// Sessions one terminal, every terminal of one profile and the server keep open, and those running a turn at once
	MaxOpenPerTerminal = Key + ".max_open_per_terminal"
	MaxLivePerProfile  = Key + ".max_live_per_profile"
	MaxLive            = Key + ".max_live_sessions"
	MaxConcurrent      = Key + ".max_concurrent_sessions"
	// Remembers each terminal's session so it can be continued there
	TerminalContinue = Key + ".terminal_continue"
	// The app opens on the newest session of its profile rather than a new session
	ResumeLast = Key + ".resume_last"
)

// Turns cut short when the server stopped, run again when it starts
const (
	AutoContinue          = Key + ".auto_continue"
	AutoContinueEnabled   = AutoContinue + ".enabled"
	AutoContinueFreshness = AutoContinue + ".freshness_minutes"
	AutoContinueAttempts  = AutoContinue + ".max_attempts"
)
