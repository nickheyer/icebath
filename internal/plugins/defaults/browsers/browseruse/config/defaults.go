package config

import (
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: browserconfig.Key,
		Title:  "Browser Use",
		About:  "Cloud browsers run by Browser Use",
		Order:  10,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Browser Use API key.",
				Help: "Get a key at browser-use.com. Used by default when no browser service is selected.", Default: "",
				Env: []string{APIKeyEnv}, Secret: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: APIKeyEnv, Title: "Browser Use"}}})
}
