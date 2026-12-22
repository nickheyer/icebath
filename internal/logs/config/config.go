package config

const (
	Key = "logging"
	// Level sets the minimum severity written to main log files.
	Level = Key + ".level"
	// MaxSize sets the byte size threshold for rotating log files.
	MaxSize = Key + ".max_size"
	// Backups sets the number of rotated log files retained per log.
	Backups = Key + ".backups"
	// Console sets the minimum log severity the server prints to its console: a level, "auto" or "off".
	Console = Key + ".console"
	// Apart lists component folder names (such as "gateway") that also write info+ records to separate <component>.log files.
	Apart = Key + ".apart"
	// Chats sets who reads logs with /logs from a chat app, a code editor or the API: "nobody" leaves them to icebath clients, "admins"
	// opens them to command admins.
	Chats = Key + ".chats"
)

// Level and Console configuration values, ordered from most verbose to least.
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
	// Auto prints full output at Debug or Trace, and warnings and errors otherwise.
	Auto = "auto"
)

// Chats access control values.
const (
	Nobody = "nobody"
	Admins = "admins"
)
