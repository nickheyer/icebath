package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Loops",
		About: "Prompts that come back to a session on their own, set with /loop and /heartbeat",
		Group: config.GroupSessions,
		Order: 45,
		Settings: []config.Setting{
			{Key: MaxTicks, Title: "Wakeups", About: "How many wakeups a loop makes before it pauses, when it names no number.",
				Help: "A loop given a number of runs of its own makes that many and ends.", Default: 100, Empty: true, Counts: "wakeups",
				Least: config.Num(1)},
			{Key: MinInterval, Title: "Minimum", About: "The shortest time a loop with an interval waits between wakeups.",
				Help: "A shorter interval asked for is raised to this.", Default: 30 * time.Second, Min: config.Bound(5 * time.Second),
				Advanced: true},
			{Key: Floor, Title: "Fastest", About: "The shortest wait of a loop given no interval.",
				Help: "It waits this long while its reports change.", Default: time.Minute, Min: config.Bound(10 * time.Second),
				Advanced: true},
			{Key: Ceiling, Title: "Slowest", About: "The longest wait of a loop given no interval.",
				Help: "While nothing changes it waits twice as long each time, up to this.", Default: 15 * time.Minute,
				Min: config.Bound(10 * time.Second), Advanced: true},
		},
	}})
}
