package config

import toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".worktrees"
	// Archive idle dirty or unpushed worktrees before removal
	ArchiveDirty = Key + ".archive_dirty"
	// Maximum untracked file size in MB included in archives
	ArchiveMaxFile = Key + ".archive_max_file_mb"
	// Days to retain archives of removed worktrees
	ArchiveRetention = Key + ".archive_retention_days"
	// Total GB limit across all worktrees before archiving idle ones
	MaxTotal = Key + ".max_total_gb"
	// Run every app launch in its own git worktree
	Own = Key + ".own_tree"
	// Fetch upstream before branching a new worktree
	Sync = Key + ".fetch_base"
)
