package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".checkpoints"
	// Enables project file snapshots for /rollback.
	Enabled = Key + ".enabled"
	// Enables automatic cleanup of expired checkpoints on startup.
	AutoPrune = Key + ".auto_prune"
	// Maximum file size in MB included in snapshots.
	MaxFileSize = Key + ".max_file_size_mb"
	// Maximum snapshots retained per project.
	MaxSnapshots = Key + ".max_snapshots"
	// Total store size limit in MB before pruning oldest snapshots.
	MaxTotalSize = Key + ".max_total_size_mb"
	// Minimum hours between automatic cleanups.
	MinInterval = Key + ".min_interval_hours"
	// Days to retain project snapshots since last activity.
	Retention = Key + ".retention_days"
	// Timeout in seconds for each checkpoint git command.
	GitTimeout = Key + ".git_timeout"
)
