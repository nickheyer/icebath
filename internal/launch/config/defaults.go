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
				Help:    "Doubled when shutdown follows a stop signal. A server also waits for its shutdown watchdog to record why a stop hung.",
				Default: 30 * time.Second, Empty: true, Env: []string{"ICEBATH_EXIT_WATCHDOG_S"}, Min: config.Bound(0), Advanced: true},
			{Key: SignalGrace, Title: "Stop grace period", About: "Time for a single-question run to finish after a stop signal.",
				Default: 1500 * time.Millisecond, Env: []string{"ICEBATH_SIGTERM_GRACE"}, Min: config.Bound(0), Advanced: true},
			{Key: StartupWatchdog, Title: "Startup watchdog", About: "Ends a stalled server start so the service manager restarts it.",
				Help: "Writes goroutine stacks to logs/startup-watchdog.log and exits with code 75 on timeout. " +
					"ICEBATH_STARTUP_WATCHDOG=0 disables it.", Default: true, Apply: config.Restart, Advanced: true},
			{Key: StartupTimeout, Title: "Startup timeout", About: "Maximum server startup duration before the watchdog exits.",
				Help: "Long phases such as database repair extend it automatically. Positive values under 30s clamp to 30s, <= 0 uses 5m. " +
					"ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S overrides.", Default: 300 * time.Second, Apply: config.Restart,
				Advanced: true},
			{Key: RespawnStarts, Title: "Server restart limit",
				About: "Server starts allowed in the restart window before backoff.",
				Help: "Each start beyond the limit waits 10s, doubling up to 5m, to prevent tight restart loops. Values <= 0 disable the " +
					"limit.", Default: 5, Counts: "starts", Env: []string{"ICEBATH_SERVER_MAX_STARTS"},
				Apply: config.Restart, Advanced: true},
			{Key: RespawnWindow, Title: "Restart window", About: "Lookback window for counting server starts.",
				Default: 120 * time.Second, Env: []string{"ICEBATH_SERVER_START_WINDOW_S"}, Apply: config.Restart, Advanced: true},
		},
	}})
}
