package config

const (
	Key = "launch"
	// SafeMode turns on the troubleshooting mode for launch sessions, which leaves out every customization: the profile's config, its
	// project rules and memory, its MCP servers, fallback models, plugins and hooks
	SafeMode = Key + ".safe_mode"
	// ExitWatchdog limits how long the process cleanup may take before the process ends anyway. A stop signal doubles the limit, and zero
	// turns the exit watchdog off
	ExitWatchdog = Key + ".exit_watchdog"
	// SignalGrace is the wait after a stop signal interrupts a one-shot run, before the run ends without its turn
	SignalGrace = Key + ".signal_grace"
	// StartupWatchdog turns on the startup watchdog for icebath server, which ends a start that stalls before the server serves, so the
	// service manager starts the server again. ICEBATH_STARTUP_WATCHDOG decides first
	StartupWatchdog = Key + ".startup_watchdog"
	// StartupTimeout is how long a server start may take before the startup watchdog ends it. ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S decides
	// first. Zero or less means 5 minutes, and a value under 30 seconds counts as 30 seconds
	StartupTimeout = Key + ".startup_watchdog_timeout"
	// RespawnStarts is the number of server starts allowed within RespawnWindow. Each further start waits a backoff first, and zero or
	// less turns the check off
	RespawnStarts = Key + ".respawn_max_starts"
	// RespawnWindow is how far back RespawnStarts counts server starts
	RespawnWindow = Key + ".respawn_window"
)
