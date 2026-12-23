package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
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
			{Key: LineShell, Title: "Shell for typed lines", About: "Shell that runs a line typed after ! in a session.",
				Help: "Leave empty for the login shell of the server's computer, or the command interpreter on Windows.", Default: "",
				Empty: true, Picks: PickShell},
		},
	}})
}
