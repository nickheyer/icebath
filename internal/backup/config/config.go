package config

const (
	Key = "backup"
	// Archive destination directory (defaults to backups under the icebath directory).
	Folder = Key + ".folder"
	// Include saved keys and passwords in full backup archives.
	Secrets = Key + ".secrets"
	// Feature Data titles excluded from full backup archives.
	Skip = Key + ".skip"
	// Number of manual archives to retain before pruning older ones.
	Keep = Key + ".keep"
	// Scheduled backup mode (off, snapshot, or full), interval, and retained archive count.
	Schedule     = Key + ".schedule"
	Every        = Key + ".every"
	ScheduleKeep = Key + ".schedule_keep"
	// Pre-update backup mode (off, snapshot, or full) and retained archive count.
	BeforeUpdate = Key + ".before_update"
	UpdateKeep   = Key + ".update_keep"
	// Number of snapshots to retain and maximum per-file byte limit for snapshots.
	Snapshots = Key + ".snapshots"
	Largest   = Key + ".snapshot_limit"
	// Automatically restore damaged databases from the newest valid snapshot.
	Mend = Key + ".mend"
	// Ed25519 public keys from other installations trusted for restore without confirmation.
	Trusted = Key + ".trusted"
)

// Backup modes for scheduled and pre-update backups.
const (
	Off      = "off"
	Snapshot = "snapshot"
	Full     = "full"
)
