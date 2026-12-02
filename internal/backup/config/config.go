package config

const (
	Key = "backup"
	// Folder archives are written to and looked for in, the backups folder of icebath's own when empty
	Folder = Key + ".folder"
	// Full backups hold the keys and passwords icebath keeps
	Secrets = Key + ".secrets"
	// Titles of what full backups leave out
	Skip = Key + ".skip"
	// Archives made by hand that are kept, the oldest removed past it
	Keep = Key + ".keep"
	// What is taken on a schedule, off, snapshot or full, how often, and the archives of the schedule kept
	Schedule     = Key + ".schedule"
	Every        = Key + ".every"
	ScheduleKeep = Key + ".schedule_keep"
	// What is taken before an update, off, snapshot or full, and the archives taken before updates kept
	BeforeUpdate = Key + ".before_update"
	UpdateKeep   = Key + ".update_keep"
	// Snapshots kept, and the largest file a snapshot copies
	Snapshots = Key + ".snapshots"
	Largest   = Key + ".snapshot_limit"
	// A damaged database is restored from the newest snapshot that holds a good copy of it
	Mend = Key + ".mend"
	// Public keys of other icebath installations whose archives are restored as this one's own
	Trusted = Key + ".trusted"
)

// What a schedule or an update takes
const (
	Off      = "off"
	Snapshot = "snapshot"
	Full     = "full"
)
