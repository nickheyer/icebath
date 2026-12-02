package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: memoryconfig.Key,
		Title:  "ByteRover",
		About:  "A knowledge tree on this machine, synced to the cloud with a key",
		Order:  30,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your ByteRover key, to sync the tree.", Help: "Get one at app.byterover.dev. Without one the tree stays here.",
				Default: "", Env: []string{"BRV_API_KEY"}, Secret: true},
			{Key: AutoExtract, Title: "Automatic", About: "Save each finished exchange and each note of the agent to the tree.", Default: true},
		},
	}})
}
