package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Startup and exit",
		About: "Safe mode, startup watchdog, restart limit, exit timeouts",
		Group: config.GroupApp,
		Order: 60,
		Settings: []config.Setting{
			{Key: SafeMode, Title: "Safe mode", About: "Start sessions without customizations.",
				Help: "Skips the settings file, project rules, memory, MCP servers, fallback models, and hooks.", Default: false,
				Env: []string{"ICEBATH_SAFE_MODE"}, Internal: true},
			{Key: ExitWatchdog, Title: "Exit timeout", About: "Maximum cleanup time before forcing exit.",
				Help: "Doubled when shutdown follows a stop signal.", Default: 30 * time.Second, Empty: true, Env: []string{"ICEBATH_EXIT_WATCHDOG_S"},
				Min: config.Bound(0), Advanced: true},
			{Key: SignalGrace, Title: "Stop grace period", About: "Time for a single-question run to finish after a stop signal.",
				Default: 1500 * time.Millisecond, Env: []string{"ICEBATH_SIGTERM_GRACE"}, Min: config.Bound(0), Advanced: true},
			{Key: StartupWatchdog, Title: "Startup watchdog", About: "Ends a server start that stalls so the service manager starts it again.",
				Help: "A start that passes the timeout without progress writes every goroutine stack to logs/startup-watchdog.log and exits " +
					"with code 75. ICEBATH_STARTUP_WATCHDOG=0 turns it off.", Default: true, Apply: config.Restart, Advanced: true},
			{Key: StartupTimeout, Title: "Startup timeout", About: "How long a server start may take before the startup watchdog ends it.",
				Help: "Database repair and other long phases extend it themselves. A value under 30 seconds counts as 30, zero or less uses " +
					"5 minutes, and ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S wins.", Default: 300 * time.Second, Apply: config.Restart,
				Advanced: true},
			{Key: RespawnStarts, Title: "Server restart limit",
				About: "Server starts allowed within the restart window before each new start waits.",
				Help: "Each start past the limit waits 10 seconds, doubling up to 5 minutes, so a crashing server cannot restart in a tight " +
					"loop. Zero or less turns the limit off.", Default: 5, Counts: "starts", Env: []string{"ICEBATH_SERVER_MAX_STARTS"},
				Apply: config.Restart, Advanced: true},
			{Key: RespawnWindow, Title: "Restart window", About: "How far back the restart limit counts server starts.",
				Default: 120 * time.Second, Env: []string{"ICEBATH_SERVER_START_WINDOW_S"}, Apply: config.Restart, Advanced: true},
		},
	}})
}
