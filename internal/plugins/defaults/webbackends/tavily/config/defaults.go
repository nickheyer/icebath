package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "Tavily",
		About:  "Search and page retrieval for agents, with free access limits",
		Order:  30,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Tavily API key.",
				Help: "Select Tavily to use it without a key. Get a key at app.tavily.com for higher limits.", Default: "",
				Env: []string{"TAVILY_API_KEY"}, Secret: true},
			{Key: BaseURL, Title: "Address", About: "Tavily API base URL.", Help: "Override only when using a proxy.", Default: DefaultBaseURL,
				Env: []string{"TAVILY_BASE_URL"}, Advanced: true},
		},
	}})
}
