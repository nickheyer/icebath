package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Group:  config.GroupApp,
		Global: true,
		Title:  "Uninstall",
		About:  "Uninstall icebath or delete profile data",
		Order:  99,
		Settings: []config.Setting{
			{Key: StopWait, Title: "Shutdown timeout", About: "Grace period for other icebath processes to exit before forced shutdown.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(10 * time.Minute)},
		},
	}})
}
