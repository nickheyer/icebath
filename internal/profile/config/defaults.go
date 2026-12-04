package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config, profiles func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Profiles",
		About:  "Separate sets of settings, providers and sessions",
		Group:  config.GroupApp,
		Order:  30,
		Settings: []config.Setting{
			{Key: Start, Title: "Default profile", About: "Default profile for new terminals.", Default: "default", Options: profiles,
				Custom: true},
		},
	}})
}
