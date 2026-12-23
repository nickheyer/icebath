package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "Keenable",
		About:  "Search and page retrieval from the Keenable index",
		Order:  90,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Keenable API key.",
				Help: "Free without a key. Get a key at keenable.ai for higher limits.", Default: "",
				Env: []string{APIKeyEnv}, Secret: true},
		},
	}})
}
