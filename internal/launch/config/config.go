package config

const (
	Key = "launch"
	// SafeMode enables troubleshooting mode for launch sessions, skipping profile config, project rules, memory, MCP servers, fallback
	// models, plugins, and hooks.
	SafeMode = Key + ".safe_mode"
	// ExitWatchdog bounds shutdown cleanup duration before forcing exit. A stop signal doubles this limit, a server's shutdown watchdog
	// backstop extends it; zero disables it.
	ExitWatchdog = Key + ".exit_watchdog"
	// SignalGrace is how long a reply of AgentService.Run gets to wind down once the run's stream ended, before the run stops following
	// it.
	SignalGrace = Key + ".signal_grace"
	// StartupWatchdog enables the startup watchdog of the server. ICEBATH_STARTUP_WATCHDOG takes precedence.
	StartupWatchdog = Key + ".startup_watchdog"
	// StartupTimeout limits server startup duration before the startup watchdog exits. ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S takes precedence.
	// Values <= 0 use 5 minutes and positive values under 30s clamp to 30s.
	StartupTimeout = Key + ".startup_watchdog_timeout"
	// RespawnStarts limits server starts within RespawnWindow before applying backoff; values <= 0 disable the check.
	RespawnStarts = Key + ".respawn_max_starts"
	// RespawnWindow sets the lookback window for RespawnStarts.
	RespawnWindow = Key + ".respawn_window"
)
