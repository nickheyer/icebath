package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register registers the providers config section and each configured provider section.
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
