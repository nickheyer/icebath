package config

import "github.com/lotekrelay/icebath/v2/internal/skills"

const (
	Key = "curator"
	// Automatic runs during idle time
	Enabled = Key + ".enabled"
	// Interval between automatic runs and required idle duration before starting
	Every = Key + ".interval_hours"
	Idle  = Key + ".min_idle_hours"
	// Unused duration before marking a skill stale or archiving it
	StaleAfter   = Key + ".stale_after_days"
	ArchiveAfter = Key + ".archive_after_days"
	// Retention duration for archived skills (0 disables deletion)
	ArchiveTTL = Key + ".archive_ttl_days"
	// Enable model-assisted merging of overlapping skills after archiving idle ones
	Consolidate = Key + ".consolidate"
	// Allow archiving unused bundled skills (shared with the skills package)
	PruneBuiltins = skills.PruneBuiltins
	// Pre-run snapshot settings: enable flag, retention count, and max age
	BackupKey     = Key + ".backup"
	BackupEnabled = BackupKey + ".enabled"
	BackupKeep    = BackupKey + ".keep"
	BackupAge     = BackupKey + ".max_age"
)

// Auxiliary model task name for the merge pass
const Task = "curator"
