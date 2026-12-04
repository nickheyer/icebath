package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "xAI web search",
		About:  "Web search through Grok with your xAI account",
		Order:  100,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Model for web searches.", Help: "Uses your connected xAI account.", Default: DefaultModel,
				Picks: providerconfig.ModelOf("xai", web.XAIOAuth)},
			{Key: AllowedDomains, Title: "Allowed sites", About: "Restrict searches to these sites.",
				Help: "Maximum five sites. Cannot be combined with Excluded sites.", Default: []string{}, Entry: &config.Entry{Noun: "site"}},
			{Key: ExcludedDomains, Title: "Excluded sites", About: "Sites to exclude from Grok searches.",
				Help: "Maximum five sites. Cannot be combined with Allowed sites.", Default: []string{}, Entry: &config.Entry{Noun: "site"}},
			{Key: Timeout, Title: "Timeout", About: "Maximum time for a search.", Default: 90 * time.Second, Advanced: true},
		},
	}})
}
