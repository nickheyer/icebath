package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "Tavily",
		About:  "Search and page extraction for agents with free limits",
		Order:  30,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Tavily API key.",
				Help: "Select Tavily to use it without a key. Get a key at app.tavily.com for higher limits.", Default: "",
				Env: []string{"TAVILY_API_KEY"}, Secret: true},
			{Key: BaseURL, Title: "Address", About: "Tavily API base URL.", Help: "Override only when using a proxy.", Default: DefaultBaseURL,
				Env: []string{"TAVILY_BASE_URL"}, Advanced: true},
		},
	}})
	// The key variable, and what a key looks like: up to three short segments, then a long body.
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: "TAVILY_API_KEY", Title: "Tavily"}},
		Shapes: []config.CredentialShape{{Pattern: `tvly-(?:[A-Za-z0-9]{1,8}-){0,3}[A-Za-z0-9]{10,}`}}})
}
