package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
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
			{Key: StopWait, Title: "Shutdown timeout", About: "Time other icebath processes get to close before an uninstall ends them.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(10 * time.Minute)},
		},
	}})
}
