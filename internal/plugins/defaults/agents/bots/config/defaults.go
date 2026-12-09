package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Bots",
		About: "Messaging between bot profiles",
		Group: config.GroupSessions,
		Order: 56,
		Settings: []config.Setting{
			{Key: Teammates, Title: "Teammate rules",
				About: "Give this bot a teammate roster and messaging instructions.",
				Help:  "Applies only to this profile's Bot Session, starting with the next message.", Default: true, Apply: config.NextMessage},
			{Key: QueueWait, Title: "Queue timeout", About: "Maximum time bot messages can wait in the session queue.",
				Help: "Expired messages are rejected and the sender can retry. Messages from people and jobs have no queue timeout.", Default: 2 * time.Minute, Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: EnvelopeTTL, Title: "Message lifetime", About: "Maximum time a message can wait to be taken up.",
				Help: "A message that waited longer, such as while icebath was not running, is rejected and the sender can retry. Leave empty " +
					"for no limit.", Default: 15 * time.Minute, Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: LoopGuard, Title: "Loop protection", About: "Stop repeated exchanges between bots.",
				Help:    "Reject bot messages for the cooldown period when the message limit is exceeded.",
				Default: true, Advanced: true},
			{Key: LoopMessages, Title: "Message limit", About: "Maximum bot messages in the counting window.",
				Default: 20, Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: LoopWindow, Title: "Counting window", About: "Time window for counting incoming bot messages.",
				Default: 5 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: LoopPause, Title: "Loop cooldown", About: "How long to reject bot messages after detecting a loop.",
				Default: 10 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: Chat, Title: "Bot Session", About: "Use this session as the profile's Bot Session.", Default: false, Internal: true},
		},
	}})
}
