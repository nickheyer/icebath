package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Uninstall",
		About:  "Remove icebath from this computer",
		Order:  90,
		Settings: []config.Setting{
			{Key: StopWait, Title: "Shutdown timeout", About: "Time for other icebath processes to exit before forcing shutdown.",
				Help: "Uninstall first asks affected icebath processes to close. After this timeout, remaining processes and their children are terminated.", Default: 30 * time.Second, Min: config.Bound(time.Second),
				Max: config.Bound(10 * time.Minute), Advanced: true},
		},
	}})
}
