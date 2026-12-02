package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "System report",
		About: "How long the report of this install waits for each part",
		Group: config.GroupApp,
		Order: 61,
		Settings: []config.Setting{
			{Key: Timeout, Title: "Part time", About: "How long each part of the report may take before it is left out.",
				Help: "A part left out is counted at the end of the report, which System and /system show.", Default: 10 * time.Second,
				Min: config.Bound(time.Second), Max: config.Bound(2 * time.Minute), Advanced: true},
			{Key: CheckTimeout, Title: "Check time", About: "How long the report may take when it asks services how they answer.",
				Help:    "Such as whether each provider takes the key it is given, which /system deep and the deep report of System ask.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(5 * time.Minute), Advanced: true},
		},
	}})
}
