package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Network",
		About:  "How icebath reaches other computers",
		Group:  config.GroupApp,
		Order:  64,
		Settings: []config.Setting{
			{Key: ForceIPv4, Title: "Prefer IPv4", About: "Reach other computers over IPv4 first, for networks whose IPv6 only times out.",
				Default: false, Env: []string{ForceIPv4Variable},
				Help: "Programs icebath starts follow it where they can, such as Node.js and ssh. It takes hold at once, with no restart."},
		},
	}})
}
