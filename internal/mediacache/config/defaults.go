package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Media files",
		About: "Received files and agent screenshots",
		Into:  sessionsconfig.Key,
		Settings: []config.Setting{
			{Key: Retention, Title: "Retention period", About: "Duration to retain unused media files.",
				Help:    "Hourly cleanup deletes unused media not accessed within this period.",
				Default: 24 * time.Hour, Empty: true, Min: config.Bound(0), Advanced: true},
		},
	}})
}
