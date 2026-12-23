package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Register registers shared chat app access settings under the gateway section.
// All env vars for these settings are Private so agent commands do not inherit them.
func Register(cfg *config.Config) {
	person := &config.Entry{Noun: "person"}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: gatewayconfig.Key,
		Into:   gatewayconfig.Key,
		Title:  "Access",
		About:  "Users allowed to message the agent on chat apps",
		Order:  10,
		Settings: []config.Setting{
			{Key: AllowedUsers, Title: "Allowed users", About: "Users allowed to message the bot across all chat apps.",
				Help:    "Enter user IDs, handles, phone numbers or email addresses. Use * to allow everyone.",
				Default: []string{}, Split: config.SplitCommas, Entry: person, Env: []string{"GATEWAY_ALLOWED_USERS"}, Private: true},
			{Key: AllowAll, Title: "Allow everyone", About: "Accept messages from anyone across all chat apps.", Default: false,
				Env: []string{"GATEWAY_ALLOW_ALL_USERS"}, Private: true},
			{Key: Strangers, Title: "Unknown users", About: "How to handle direct messages from users without access.",
				Help: "Apps with a user allowlist issue codes only when pairing is enabled.", Default: Pair,
				Env: []string{"GATEWAY_UNAUTHORIZED_DM_BEHAVIOR"}, Private: true, Options: config.Options(
					config.Option{Value: Pair, Title: "Pairing code", About: "Send a code for you to approve in icebath"},
					config.Option{Value: Ignore, Title: "Ignore", About: "Leave the message unanswered"},
					config.Option{Value: Decline, Title: "Decline", About: "Send the decline message once a day"},
				)},
			{Key: DeclineMessage, Title: "Decline message", About: "Reply sent to unknown users when access is declined.",
				Default: DefaultDecline, Env: []string{"GATEWAY_UNAUTHORIZED_DM_DECLINE_MESSAGE"}, Private: true},
			{Key: Notify, Title: "Access requests", About: "Notify you when an unknown user messages the bot.",
				Help: "Notify once per user in icebath with approval instructions. If no code was issued, also notify the app's home chat.", Default: true},
			{Key: BlockedUsers, Title: "Blocked users", About: "Ignore these users on every chat app, even if another rule allows them.",
				Help: "Enter user IDs, handles, phone numbers or email addresses.", Default: []string{},
				Split: config.SplitCommas, Entry: person, Env: []string{"GATEWAY_BLOCKED_USERS"}, Private: true, Advanced: true},
			{Key: Admins, Title: "Approvers", About: "Users who can grant or revoke access through a direct message to the bot.",
				Help:    "Use /pairing in a direct chat. Enter each approver as app:user_id.",
				Default: []string{}, Split: config.SplitCommas, Entry: person, Env: []string{"GATEWAY_ADMINS"}, Private: true,
				Advanced: true},
			{Key: CodeLifetime, Title: "Code expiry", About: "Time allowed to approve an issued pairing code.",
				Default: DefaultLifetime, Min: config.Bound(time.Minute), Advanced: true},
			{Key: CodeInterval, Title: "Code cooldown", About: "Minimum wait before an unknown user receives another code.",
				Default: DefaultInterval, Min: config.Bound(time.Minute), Advanced: true},
			{Key: MaxPending, Title: "Pending limit", About: "Maximum pending pairing codes per chat app.",
				Default: DefaultPending, Counts: "codes", Least: config.Num(1), Advanced: true},
			{Key: MaxFailures, Title: "Attempt limit", About: "Consecutive incorrect codes allowed before a temporary lockout.",
				Default: DefaultFailures, Counts: "codes", Least: config.Num(1), Advanced: true},
			{Key: Lockout, Title: "Lockout", About: "How long to block code attempts after too many failures.", Default: DefaultLockout,
				Min: config.Bound(time.Minute), Advanced: true},
			{Key: BotLoopGuard, Title: "Loop protection", About: "Pause replies when bots repeatedly trigger each other.", Default: true,
				Advanced: true},
			{Key: BotLoopEvents, Title: "Message limit",
				About:   "Maximum bot messages per chat within the counting window before replies pause.",
				Default: DefaultLoopEvents, Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: BotLoopWindow, Title: "Counting window", About: "Time window for counting bot messages.",
				Default: DefaultLoopWindow, Min: config.Bound(time.Second), Advanced: true},
			{Key: BotLoopCooldown, Title: "Loop cooldown", About: "How long to pause replies after detecting a bot loop.",
				Default: DefaultLoopCooldown, Min: config.Bound(time.Second), Advanced: true},
			{Key: BotLoopHops, Title: "Bot exchange limit",
				About:   "Bot messages answered in a row in a chat before a person writes there again.",
				Help:    "A bot repeating the same message counts once. An exchange idle for the loop cooldown starts over.",
				Default: DefaultLoopHops, Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: BotReplies, Title: "Answer bot replies",
				About: "Answer a bot that replies to the answer this bot just gave it.",
				Help:  "When off, a bot answering this bot's reply ends the exchange.", Default: false, Advanced: true},
		},
	}})
}
