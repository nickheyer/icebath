package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Startup and exit",
		About: "Startup behavior and shutdown timeouts",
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
		},
	}})
}
