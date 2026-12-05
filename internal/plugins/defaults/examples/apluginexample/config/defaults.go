package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Example plugin",
		About: "Settings template for plugin authors",
		Settings: []config.Setting{
			{Key: Greeting, Title: "Greeting", About: "The text the example plugin shows.", Default: "hello"},
		},
	}})
}
