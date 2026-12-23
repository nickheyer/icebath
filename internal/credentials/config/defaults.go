package config

import "github.com/lotekrelay/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Credentials",
		About: "Credential and sign-in sources",
		Group: config.GroupSecrets,
		Order: 30,
		Settings: []config.Setting{
			{Key: AdoptExternal, Title: "Borrow program sign-ins", About: "Allow providers to reuse sign-ins stored by other programs.",
				Help:    "Sharing a sign-in with another program can cause token-renewal conflicts. When off, providers only use credentials saved in icebath.",
				Default: true},
		},
	}})
}
