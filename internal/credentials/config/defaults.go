package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Credentials",
		About: "Where keys and sign-ins may come from",
		Group: config.GroupSecrets,
		Order: 30,
		Settings: []config.Setting{
			{Key: AdoptExternal, Title: "Borrow program sign-ins", About: "Let providers use sign-ins that other programs keep on this computer.",
				Help:    "A program and icebath that renew one sign-in can sign each other out. When off, providers use only the keys and sign-ins icebath keeps.",
				Default: true},
		},
	}})
}
