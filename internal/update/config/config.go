package config

const (
	Key = "updates"
	// Whether icebath looks for a newer version on its own, and how long it waits before it looks again
	Check      = Key + ".check"
	CheckEvery = Key + ".check_every"
	// Longest the other terminals and servers of the install get to finish their work before an update that changes what the stores keep
	// closes them
	Drain = Key + ".drain_timeout"
	// Servers a service manager runs are restarted through it once the new program is in place
	Restart = Key + ".restart"
	// Programs features installed are brought to the versions the new program pins at its first start
	Programs = Key + ".refresh_programs"
	// What an update of a source checkout does with changes not committed there, and when another branch is checked out
	LocalChanges = Key + ".local_changes"
	OtherBranch  = Key + ".other_branch"
	// Repository the releases come from, and where the channels other than stable and main are published
	Repository = Key + ".repository"
	Archive    = Key + ".archive"
	// Channel each install of this computer follows, by the id of the install, with the folder of its program
	Installs = Key + ".installs"
)

// Fields of the record of an install
const (
	InstallPath    = "path"
	InstallChannel = "channel"
)

// What an update of a checkout does with changes not committed there
const (
	Stash   = "stash"
	Discard = "discard"
)

// What an update of a checkout does when another branch than the one of its channel is checked out
const (
	Switch  = "switch"
	InPlace = "in_place"
	Leave   = "leave"
)

// Where the channel archive is published
const DefaultArchive = "https://raw.githubusercontent.com/nickheyer/icebath/main/releases"
