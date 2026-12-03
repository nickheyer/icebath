package config

const (
	Key = "logging"
	// Least weight of the records the logs of every record keep: one of the levels
	Level = Key + ".level"
	// Bytes a log file grows to before it is turned over
	MaxSize = Key + ".max_size"
	// Turned over files of each log kept
	Backups = Key + ".backups"
	// Least weight of the records the terminal shows while the app does not draw on it: one of the levels, or off; empty for every record
	// the logs keep while Level is debug or trace, and otherwise none of a window or a command and the warnings and errors of icebath
	// server
	Terminal = Key + ".terminal"
	// Parts of icebath whose records also go to a log of their own named for the part, each a folder of the code, such as gateway for the
	// chat apps
	Apart = Key + ".apart"
	// Who may read the logs where icebath is reached from elsewhere, such as a chat app: nobody, or whoever may run every command there
	Chats = Key + ".chats"
)

// Values of Level, and of Terminal with Off and Auto, the level that keeps the most first
const (
	// Each step, and the finer ones written below those, as the libraries icebath is built on write theirs
	Trace = "trace"
	Debug = "debug"
	Info  = "info"
	Warn  = "warn"
	Error = "error"
	// Only what stopped icebath or a part of it
	Critical = "critical"
	Off      = "off"
	// Auto shows the whole log at Debug or finer. Otherwise it shows a server's warnings and errors.
	Auto = "auto"
)

// Values of Chats
const (
	Nobody = "nobody"
	Admins = "admins"
)
