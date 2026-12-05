package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Network",
		About:  "IPv4 and IPv6 preference",
		Group:  config.GroupApp,
		Order:  64,
		Settings: []config.Setting{
			{Key: ForceIPv4, Title: "Prefer IPv4", About: "Try IPv4 first on networks with unreliable IPv6.",
				Default: false, Env: []string{ForceIPv4Variable},
				Help: "Applies immediately. Programs launched by icebath follow this setting where supported."},
		},
	}})
}
