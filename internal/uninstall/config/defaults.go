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
		About:  "Removing icebath from this computer",
		Order:  90,
		Settings: []config.Setting{
			{Key: StopWait, Title: "Closing wait", About: "How long other icebath terminals and servers get to close before they are ended.",
				Help: "An uninstall tells every other icebath of this computer it touches to close first. One still running after this long is " +
					"ended, with what it started.", Default: 30 * time.Second, Min: config.Bound(time.Second),
				Max: config.Bound(10 * time.Minute), Advanced: true},
		},
	}})
}
