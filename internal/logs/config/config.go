package config

const (
	Key = "logging"
	// Level sets the minimum severity written to main log files.
	Level = Key + ".level"
	// MaxSize sets the byte size threshold for rotating log files.
	MaxSize = Key + ".max_size"
	// Backups sets the number of rotated log files retained per log.
	Backups = Key + ".backups"
	// Terminal sets the minimum log severity printed to the console when the terminal app is not drawing (or "auto"/"off").
	Terminal = Key + ".terminal"
	// Apart lists component folder names (such as "gateway") that also write info+ records to separate <component>.log files.
	Apart = Key + ".apart"
	// Chats controls who can read profile logs from remote surfaces such as chat apps ("nobody" or "admins").
	Chats = Key + ".chats"
)

// Level and Terminal configuration values, ordered from most verbose to least.
const (
	// Trace logs all events including detailed dependency library traces.
	Trace = "trace"
	Debug = "debug"
	Info  = "info"
	Warn  = "warn"
	Error = "error"
	// Critical logs only fatal errors that halt icebath or a component.
	Critical = "critical"
	Off      = "off"
	// Auto shows full output at Debug or Trace, and server warnings and errors otherwise.
	Auto = "auto"
)

// Chats access control values.
const (
	Nobody = "nobody"
	Admins = "admins"
)
