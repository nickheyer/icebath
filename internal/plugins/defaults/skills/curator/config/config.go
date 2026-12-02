package config

import "github.com/nickheyer/icebath/v2/internal/skills"

const (
	Key = "curator"
	// Runs on its own while the user is away
	Enabled = Key + ".enabled"
	// Time between the runs of its own, and how long the user must be away before one starts
	Every = Key + ".interval_hours"
	Idle  = Key + ".min_idle_hours"
	// Time unused before a skill is marked stale, and before it is archived
	StaleAfter   = Key + ".stale_after_days"
	ArchiveAfter = Key + ".archive_after_days"
	// Archived skills older than this are deleted, 0 keeps them
	ArchiveTTL = Key + ".archive_ttl_days"
	// A model merges skills that overlap after the idle ones are archived
	Consolidate = Key + ".consolidate"
	// The curator may archive bundled skills nobody used, which the skill folders read too
	PruneBuiltins = skills.PruneBuiltins
	// A snapshot of the skills tree before a run changes it, how many are kept and how long
	BackupKey     = Key + ".backup"
	BackupEnabled = BackupKey + ".enabled"
	BackupKeep    = BackupKey + ".keep"
	BackupAge     = BackupKey + ".max_age"
)

// Helper model task of the merge pass
const Task = "curator"
