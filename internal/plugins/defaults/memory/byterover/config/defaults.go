package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
)

func Register(cfg *config.Config) {
	// What a ByteRover key looks like.
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `brv_[A-Za-z0-9]{10,}`},
	}})
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: memoryconfig.Key,
		Title:  "ByteRover",
		About:  "Local knowledge tree with optional cloud sync",
		Order:  30,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "ByteRover API key for cloud sync.", Help: "Get a key at app.byterover.dev. Without a key, data stays local.",
				Default: "", Env: []string{"BRV_API_KEY"}, Secret: true},
			{Key: AutoExtract, Title: "Auto-save", About: "Save completed exchanges and agent notes to the knowledge tree.", Default: true},
		},
	}})
}
