package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Shell commands",
		About:  "Shell integration and tab completion",
		Group:  config.GroupApp,
		Order:  63,
		Settings: []config.Setting{
			{Key: Completions, Title: "Completions", About: "Install tab completion when setting up icebath in your shells.",
				Help:    "Supports commands, flags, and arguments in Bash, zsh, fish, and PowerShell.",
				Default: false},
		},
	}})
}
