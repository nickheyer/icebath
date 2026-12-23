package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	// Exchange limits only apply when loop protection is enabled.
	guarded := &config.When{Key: LoopGuard, Is: []string{"true"}}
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
				Help: "Expired messages are rejected and the sender can retry. User and job messages have no queue timeout.", Default: 2 * time.Minute, Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: EnvelopeTTL, Title: "Message lifetime", About: "Maximum time a queued message can wait for delivery.",
				Help: "Messages waiting longer, such as while icebath was stopped, are rejected and can be retried. Leave blank for no limit.", Default: 15 * time.Minute, Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: LoopGuard, Title: "Loop protection", About: "Stop repeated exchanges between bots.",
				Help:    "Reject bot messages for the cooldown period when the message limit is exceeded.",
				Default: true, Advanced: true},
			{Key: LoopMessages, Title: "Message limit", About: "Maximum bot messages in the counting window.",
				Default: 20, Counts: "messages", Least: config.Num(1), Advanced: true, ShownWhen: guarded},
			{Key: LoopWindow, Title: "Counting window", About: "Time window for counting incoming bot messages.",
				Default: 5 * time.Minute, Min: config.Bound(time.Second), Advanced: true, ShownWhen: guarded},
			{Key: LoopPause, Title: "Loop cooldown", About: "How long to reject bot messages after detecting a loop.",
				Default: 10 * time.Minute, Min: config.Bound(time.Second), Advanced: true, ShownWhen: guarded},
			{Key: LoopHops, Title: "Exchange length", About: "Maximum messages allowed in a single bot exchange.",
				Help: "Messages past this limit are refused and the sender is notified. User or job messages start a new exchange.", Default: 4,
				Counts: "messages", Least: config.Num(1), Advanced: true, ShownWhen: guarded},
			{Key: LoopReplies, Title: "Replies need answers", About: "Require replies to a bot to expect an answer.",
				Help: "When off, replies to a bot are marked no-reply so two bots stop after one round.", Default: false, Advanced: true,
				ShownWhen: guarded},
			{Key: Failures, Title: "Failure reports", About: "Deliver failed job reports into the Bot Session.",
				Help:    "When off, failure reports are recorded as not delivered and the bot is not woken for them.",
				Default: true, Advanced: true},
			{Key: Commands, Title: "Teammate commands", About: "Commands other bots may run in this profile besides skill commands.",
				Help:    "Applies to local bots, peer icebath bots, and room hosts. When blank, they can only run skill commands.",
				Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "command"}, Advanced: true},
			{Key: Chat, Title: "Bot Session", About: "Use this session as the profile's Bot Session.", Default: false, Internal: true},
		},
	}})
}
