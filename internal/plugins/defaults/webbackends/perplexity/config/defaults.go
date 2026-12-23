package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "Perplexity",
		About:  "Ranked search results with relevant page excerpts",
		Order:  60,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Perplexity API key.", Help: "Get a key at perplexity.ai/account/api.", Default: "",
				Env: []string{"PERPLEXITY_API_KEY"}, Secret: true},
			{Key: BaseURL, Title: "Address", About: "Perplexity API base URL.", Help: "Override only when using a proxy.",
				Default: DefaultBaseURL, Env: []string{"PERPLEXITY_BASE_URL"}, Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: "PERPLEXITY_API_KEY", Title: "Perplexity"}},
		Shapes: []config.CredentialShape{{Pattern: `pplx-[A-Za-z0-9]{10,}`}}})
}
