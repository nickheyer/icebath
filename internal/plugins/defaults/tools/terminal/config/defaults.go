package config

import (
	"time"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Terminal tool",
		About:  "Command execution and environment details",
		Order:  30,
		Into:   terminalconfig.Key,
		Settings: []config.Setting{
			{Key: WaitNotify, Title: "Completion notices", About: "Notify the agent when a quiet background process finishes.",
				Default: true, Env: []string{"TERMINAL_PROCESS_WAIT_AUTO_NOTIFY"}},
			{Key: MaxForeground, Title: "Foreground timeout", About: "Maximum time a command can run in the foreground.",
				Help: "Commands requesting more time run in the background.", Default: 10 * time.Minute,
				Env: []string{"TERMINAL_MAX_FOREGROUND_TIMEOUT"}},
			{Key: EnvironmentHint, Title: "Environment note", About: "Additional environment details to share with the agent.",
				Default: "", Empty: true, Apply: config.NewSessions},
		},
	}, {
		Key:     Windows,
		Parent:  appconfig.Key,
		Title:   "Terminal windows",
		About:   "Shell windows opened with /terminal",
		Order:   20,
		Into:    config.GeneralKey,
		Clients: []string{config.ClientTUI},
		Settings: []config.Setting{
			{Key: Shell, Title: "Shell", About: "Shell for terminal windows.", Help: "Enter the shell command and arguments.",
				Default: "", Empty: true, Picks: PickShell},
			{Key: Scrollback, Title: "Scrollback", About: "Lines of terminal history to retain.", Default: term.DefaultScrollback,
				Counts: "lines", Least: config.Num(0)},
		},
	}})
}
