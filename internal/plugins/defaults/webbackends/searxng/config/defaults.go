package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "SearXNG",
		About:  "Search through your own SearXNG server",
		Order:  70,
		Settings: []config.Setting{
			{Key: URL, Title: "Address", About: "SearXNG server URL.", Default: "", Env: []string{"SEARXNG_URL"}, Private: true},
		},
	}})
}
