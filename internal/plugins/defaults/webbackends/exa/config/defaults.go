package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "Exa",
		About:  "Semantic search and page retrieval with free access limits",
		Order:  20,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Exa API key.", Help: "Get a key at exa.ai. Keyless searches are free with rate limits.",
				Default: "", Env: []string{"EXA_API_KEY"}, Secret: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: "EXA_API_KEY", Title: "Exa"}},
		Shapes: []config.CredentialShape{{Pattern: `exa_[A-Za-z0-9]{10,}`}}})
}
