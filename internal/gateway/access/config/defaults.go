package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Registers the settings of who may write that every chat app shares, listed on the page of the chat apps, whose own section is
// registered before them
func Register(cfg *config.Config) {
	person := &config.Entry{Noun: "person"}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: gatewayconfig.Key,
		Into:   gatewayconfig.Key,
		Title:  "Access",
		About:  "Who may write to the agent on any chat app",
		Order:  10,
		Settings: []config.Setting{
			{Key: AllowedUsers, Title: "Allowed everywhere", About: "People who may write to the bot on every chat app.",
				Help:    "Each is an id, a handle, a phone number or an email address of a person on any app. A star lets everyone in.",
				Default: []string{}, Split: config.SplitCommas, Entry: person, Env: []string{"GATEWAY_ALLOWED_USERS"}},
			{Key: AllowAll, Title: "Everyone", About: "Let anyone write to the bot on every chat app.", Default: false,
				Env: []string{"GATEWAY_ALLOW_ALL_USERS"}},
			{Key: Strangers, Title: "Strangers", About: "What someone the bot does not know gets for writing to it directly.",
				Help: "A chat app that lists the people allowed on it gives no codes unless it is set to pairing.", Default: Pair,
				Env: []string{"GATEWAY_UNAUTHORIZED_DM_BEHAVIOR"}, Options: config.Options(
					config.Option{Value: Pair, Title: "Pairing code", About: "A code that you approve in icebath"},
					config.Option{Value: Ignore, Title: "Nothing", About: "The message is left unanswered"},
					config.Option{Value: Decline, Title: "Decline", About: "The decline message, once a day"},
				)},
			{Key: DeclineMessage, Title: "Decline message", About: "What a stranger is told when strangers are declined.",
				Default: DefaultDecline, Env: []string{"GATEWAY_UNAUTHORIZED_DM_DECLINE_MESSAGE"}},
			{Key: Notify, Title: "Tell me", About: "Tell you when someone new writes to a chat app.",
				Help: "You hear of each stranger once: in icebath with where to approve them, and in the home chat of the app when they got no " +
					"code.", Default: true},
			{Key: BlockedUsers, Title: "Blocked everywhere", About: "People that no chat app answers, whatever else lets them in.",
				Help: "Each is an id, a handle, a phone number or an email address of a person on any app.", Default: []string{},
				Split: config.SplitCommas, Entry: person, Env: []string{"GATEWAY_BLOCKED_USERS"}, Advanced: true},
			{Key: Admins, Title: "Approvers", About: "People who may approve and revoke others from a direct chat with the bot.",
				Help:    "Each types /pairing in a direct chat with the bot. An entry is an app, a colon and an id on that app.",
				Default: []string{}, Split: config.SplitCommas, Entry: person, Env: []string{"GATEWAY_ADMINS"}, Advanced: true},
			{Key: CodeLifetime, Title: "Code lifetime", About: "How long a pairing code can be approved after it was given.",
				Default: DefaultLifetime, Min: config.Bound(time.Minute), Advanced: true},
			{Key: CodeInterval, Title: "Code wait", About: "How long a stranger waits before another pairing code is given.",
				Default: DefaultInterval, Min: config.Bound(time.Minute), Advanced: true},
			{Key: MaxPending, Title: "Waiting codes", About: "How many pairing codes of one chat app may wait at the same time.",
				Default: DefaultPending, Counts: "codes", Least: config.Num(1), Advanced: true},
			{Key: MaxFailures, Title: "Wrong codes", About: "How many wrong codes in a row stop codes from being taken for a while.",
				Default: DefaultFailures, Counts: "codes", Least: config.Num(1), Advanced: true},
			{Key: Lockout, Title: "Lockout", About: "How long no code is taken after too many wrong ones.", Default: DefaultLockout,
				Min: config.Bound(time.Minute), Advanced: true},
			{Key: BotLoopGuard, Title: "Bot loop guard", About: "Stop answering when bots keep setting each other off in a chat.", Default: true,
				Advanced: true},
			{Key: BotLoopEvents, Title: "Bot loop messages",
				About:   "How many messages of bots a chat may bring in the window before it is left alone.",
				Default: DefaultLoopEvents, Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: BotLoopWindow, Title: "Bot loop window", About: "The time span over which the messages of bots are counted.",
				Default: DefaultLoopWindow, Min: config.Bound(time.Second), Advanced: true},
			{Key: BotLoopCooldown, Title: "Bot loop pause", About: "How long a chat is left alone after bots were caught in a loop.",
				Default: DefaultLoopCooldown, Min: config.Bound(time.Second), Advanced: true},
		},
	}})
}
