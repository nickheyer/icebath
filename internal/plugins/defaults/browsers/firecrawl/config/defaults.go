package config

import (
	"time"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: browserconfig.Key,
		Title:  "Firecrawl browser",
		About:  "Cloud browsers that use your Firecrawl API key",
		Order:  30,
		Settings: []config.Setting{
			{Key: TTL, Title: "Lifetime", About: "Maximum Firecrawl browser session duration.",
				Help: "Sessions use your Firecrawl API key.", Default: 5 * time.Minute, Min: config.Bound(time.Second),
				Env: []string{"FIRECRAWL_BROWSER_TTL", browserconfig.SessionTimeoutEnv}, Private: true, Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: APIKeyEnv, Title: "Firecrawl"}, {Name: APIURLEnv}},
		Shapes: []config.CredentialShape{{Pattern: `fc-[A-Za-z0-9]{10,}`}}})
}
