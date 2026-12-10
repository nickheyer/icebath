package config

const (
	Key   = "sessions"
	Store = Key + ".store"
	// Automatic cleanup of old sessions on server startup and retention threshold.
	AutoPrune     = Key + ".auto_prune"
	RetentionDays = Key + ".retention_days"
	// Cooldown before re-prompting about low disk space after snoozing.
	PruneAsk = Key + ".auto_prune_ask_after"
	// Minimum interval between automatic archive or cleanup runs.
	MinIntervalHours = Key + ".min_interval_hours"
	VacuumAfterPrune = Key + ".vacuum_after_prune"
	// Minimum interval between database compactions.
	MinVacuumIntervalDays = Key + ".min_vacuum_interval_days"
	AutoArchive           = Key + ".auto_archive"
	AutoArchiveDays       = Key + ".auto_archive_days"
	// Idle timeouts after the last window closes or after a reply without an active window.
	KeptAfterWindow   = Key + ".kept_after_window_s"
	KeptAfterReply    = Key + ".kept_after_reply_s"
	MaxExportMessages = Key + ".max_export_messages"
	MaxResumeMessages = Key + ".max_resume_messages"
	ShowSubagents     = Key + ".show_subagents"
	// Open session limits per terminal, per profile, server-wide, and for concurrent replies.
	MaxOpenPerTerminal = Key + ".max_open_per_terminal"
	MaxLivePerProfile  = Key + ".max_live_per_profile"
	MaxLive            = Key + ".max_live_sessions"
	MaxConcurrent      = Key + ".max_concurrent_sessions"
	// Remember the last session per terminal for continuation.
	TerminalContinue = Key + ".terminal_continue"
	// Open the profile's latest session at startup instead of starting a new one.
	ResumeLast = Key + ".resume_last"
)

// Settings for resuming replies interrupted by a server shutdown.
const (
	AutoContinue          = Key + ".auto_continue"
	AutoContinueEnabled   = AutoContinue + ".enabled"
	AutoContinueFreshness = AutoContinue + ".freshness_minutes"
	AutoContinueAttempts  = AutoContinue + ".max_attempts"
)
