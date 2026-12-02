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
			{Key: Retention, Title: "File keeping", About: "How long the files people send are kept for the agent to read.",
				Help:    "Images, recordings, videos, documents and screenshots that nothing touched for this long are deleted, once an hour.",
				Default: 24 * time.Hour, Zero: "For good", Min: config.Bound(0), Advanced: true},
		},
	}})
}
