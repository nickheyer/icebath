package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Loops",
		About: "Recurring session prompts set with /loop and /heartbeat",
		Group: config.GroupSessions,
		Order: 45,
		Settings: []config.Setting{
			{Key: MaxTicks, Title: "Run limit", About: "Default number of loop runs before pausing.",
				Help: "Loops with an explicit run count end after that many runs.", Default: 100, Empty: true, Counts: "wakeups",
				Least: config.Num(1)},
			{Key: MinInterval, Title: "Minimum interval", About: "Shortest allowed interval between loop runs.",
				Help: "Shorter requested intervals are raised to this minimum.", Default: 30 * time.Second, Min: config.Bound(5 * time.Second),
				Advanced: true},
			{Key: Floor, Title: "Active interval", About: "Minimum delay for loops without a fixed interval.",
				Help: "Use this delay while results keep changing.", Default: time.Minute, Min: config.Bound(10 * time.Second),
				Advanced: true},
			{Key: Ceiling, Title: "Idle interval limit", About: "Maximum delay for loops without a fixed interval.",
				Help: "Double the delay after unchanged results, up to this limit.", Default: 15 * time.Minute,
				Min: config.Bound(10 * time.Second), Advanced: true},
		},
	}})
}
