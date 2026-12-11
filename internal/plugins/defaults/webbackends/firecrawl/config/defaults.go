package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "Firecrawl",
		About:  "Cloud or self-hosted Firecrawl search and page retrieval",
		Order:  10,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Firecrawl API key.",
				Help: "Get a key at firecrawl.dev. With a key, Firecrawl also reads scanned PDFs.", Default: "", Env: []string{APIKeyEnv}, Secret: true},
			{Key: APIURL, Title: "Address", About: "Cloud or self-hosted Firecrawl API URL.", Default: Cloud, Env: []string{APIURLEnv},
				Private: true, Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: APIKeyEnv, Title: "Firecrawl"}, {Name: APIURLEnv}},
		Shapes: []config.CredentialShape{{Pattern: `fc-[A-Za-z0-9]{10,}`}}})
}
