package config

const (
	Key = "updates"
	// Background update check settings.
	Check      = Key + ".check"
	CheckEvery = Key + ".check_every"
	// Drain is the timeout for other processes to finish active work before an update stops them: every process when the data format
	// changes, servers started by hand, which stop rather than keep running the old version, and servers a scheduled task restarts.
	Drain = Key + ".drain_timeout"
	// Restart restarts supervised servers after updating.
	Restart = Key + ".restart"
	// RestartWarning is how long a restart of this server waits for work in progress before it logs what it waits for, and again
	// each time that long passes.
	RestartWarning = Key + ".restart_warning"
	// Programs updates managed programs to pinned versions on first startup.
	Programs = Key + ".refresh_programs"
	// Checkout behavior settings for uncommitted changes and non-channel branches.
	LocalChanges = Key + ".local_changes"
	OtherBranch  = Key + ".other_branch"
	// Repository and channel archive URLs.
	Repository = Key + ".repository"
	Archive    = Key + ".archive"
	// Installs stores per-installation update channels and paths.
	Installs = Key + ".installs"
)

// Install record fields.
const (
	InstallPath    = "path"
	InstallChannel = "channel"
)

// LocalChanges option values.
const (
	Stash   = "stash"
	Discard = "discard"
)

// OtherBranch option values.
const (
	Switch  = "switch"
	InPlace = "in_place"
	Leave   = "leave"
)

// DefaultArchive is the default channel archive URL.
const DefaultArchive = "https://raw.githubusercontent.com/lotekrelay/icebath/main/releases"
