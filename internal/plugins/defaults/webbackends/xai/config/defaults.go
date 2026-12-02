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
			{Key: Model, Title: "Model", About: "The model that runs the searches.", Help: "Searches run on the xAI account you connected.", Default: DefaultModel,
				Zero: DefaultModel, Picks: providerconfig.ModelOf("xai", web.XAIOAuth)},
			{Key: AllowedDomains, Title: "Allowed", About: "The only sites that searches may use.",
				Help: "At most five. Cannot be set together with Excluded.", Default: []string{}, Entry: &config.Entry{Noun: "site"}},
			{Key: ExcludedDomains, Title: "Excluded", About: "Sites that searches through Grok leave out.",
				Help: "At most five. Cannot be set together with Allowed.", Default: []string{}, Entry: &config.Entry{Noun: "site"}},
			{Key: Timeout, Title: "Timeout", About: "How long to wait for one search.", Default: 90 * time.Second, Advanced: true},
		},
	}})
}
