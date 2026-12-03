package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Bots",
		About: "How the profiles that are bots message each other",
		Group: config.GroupSessions,
		Order: 56,
		Settings: []config.Setting{
			{Key: Teammates, Title: "Teammate rules",
				About: "Gives the bot of this profile the roster of the other bots and a way to message them.",
				Help: "The roster and the way to message go into the Bot Session of this profile alone, from the next message on once this " +
					"changes.", Default: true, Apply: config.NextMessage},
			{Key: QueueWait, Title: "Queue wait", About: "Longest a message from another bot waits behind what goes on in this Bot Session.",
				Help: "Past it the message is not delivered, and the bot that sent it is told it may send it again. Messages from people " +
					"and jobs wait as long as it takes.", Default: 2 * time.Minute, Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: LoopGuard, Title: "Loop guard", About: "Stops bots that keep messaging this one back and forth.",
				Help:    "Once other bots send more messages than the window allows, the messages of bots are refused for the pause.",
				Default: true, Advanced: true},
			{Key: LoopMessages, Title: "Loop messages", About: "Most messages other bots may send this Bot Session within the window.",
				Default: 20, Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: LoopWindow, Title: "Loop window", About: "Time over which the messages of other bots are counted.",
				Default: 5 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: LoopPause, Title: "Loop pause", About: "How long the messages of other bots are refused once the guard stopped a loop.",
				Default: 10 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: Chat, Title: "Bot Session", About: "Marks a session as the Bot Session of a profile.", Default: false, Internal: true},
		},
	}})
}
