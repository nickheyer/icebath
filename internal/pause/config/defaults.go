package config

import "github.com/lotekrelay/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Emergency stop",
		About: "Pause automatic activity",
		Group: config.GroupSafety,
		Order: 5,
		Settings: []config.Setting{
			{Key: Interrupt, Title: "Stop active work", About: "Stop active replies and runs when pausing icebath.",
				Help:    "When disabled, let active work finish but block new work. Interrupted tasks are requeued where supported.",
				Default: true},
			{Key: Chats, Title: "From chat apps", About: "Allow authorized chat users to pause and resume icebath.",
				Help:    "Requires permission for all commands or for pause and unpause. When disabled, only your icebath client can pause or resume.",
				Default: true},
		},
	}})
}
