package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Media files",
		About: "Files people send and screenshots the agent takes",
		Group: config.GroupMedia,
		Order: 30,
		Settings: []config.Setting{
			{Key: Retention, Title: "Retention", About: "How long to keep unused media files.",
				Help:    "Hourly cleanup deletes images, recordings, videos, documents, and screenshots not accessed within this period.",
				Default: 24 * time.Hour, Empty: true, Min: config.Bound(0), Advanced: true},
		},
	}})
}
