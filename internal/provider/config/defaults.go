package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the section of the providers, and the sections of each provider of the profile under it
func Register(cfg *config.Config, providers config.Registrant) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Providers",
		About: "Models, accounts and API keys",
		Group: config.GroupModels,
		Order: 10,
	}})
	cfg.Register(providers)
}
