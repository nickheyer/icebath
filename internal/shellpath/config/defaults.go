package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Shell commands",
		About:  "The icebath command and completions in your shells",
		Group:  config.GroupApp,
		Order:  63,
		Settings: []config.Setting{
			{Key: Completions, Title: "Completions", About: "Write the tab completions of icebath for each shell you use when it is set up.",
				Help:    "Bash, zsh, fish and PowerShell then complete the commands, flags and arguments of icebath as you press tab.",
				Default: false},
		},
	}})
}
