package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Emergency stop",
		About: "Hold everything icebath does by itself",
		Group: config.GroupSafety,
		Order: 5,
		Settings: []config.Setting{
			{Key: Interrupt, Title: "Stop work going on", About: "Stop the replies and runs going on when icebath is paused.",
				Help:    "Off, what goes on ends by itself and nothing new starts. Work cut short waits for its turn again where its feature allows.",
				Default: true},
			{Key: Chats, Title: "From chat apps", About: "Let people of the chat apps pause icebath and lift the stop.",
				Help:    "Those a chat app lets run every command, or pause and unpause by name. Off, only the app and its windows can.",
				Default: true},
		},
	}})
}
