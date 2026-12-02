package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access WhatsApp has: groups, names people call the account by, and phone numbers for ids
var Shape = access.Shape{Env: "WHATSAPP", Groups: true, Mentions: true, ID: "a phone number with its country code and no plus sign"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: PhoneNumber, Title: "Number", About: "The phone number of the WhatsApp account that is linked.",
			Help: "With the country code, such as +15551234567. Once it is set, icebath shows a code to type under Linked devices in " +
				"WhatsApp on your phone.", Default: "", Env: []string{"WHATSAPP_PHONE_NUMBER"}},
		{Key: Mode, Title: "Account", About: "Whose account is linked, which decides whose messages are answered.", Default: ModeBot,
			Env: []string{"WHATSAPP_MODE"}, Options: config.Options(
				config.Option{Value: ModeBot, Title: "The agent's own", About: "Whoever writes to the number is answered"},
				config.Option{Value: ModeSelf, Title: "Yours", About: "Only what you write in the chat with yourself"},
			)},
	}
	settings = append(settings, gatewayconfig.Common(Name, "WhatsApp", gatewayconfig.Has{Reactions: true, Quotes: true,
		Tier: gatewayconfig.TierMedium})...)
	settings = append(settings,
		config.Setting{Key: ReplyPrefix, Title: "Answer heading", About: "A line put before each answer in the chat with yourself.",
			Help:    "It tells the agent's words from your own, as both come from your account. Write \\n in it to start a new line.",
			Default: DefaultHeading, Zero: "None", Env: []string{"WHATSAPP_REPLY_PREFIX"}},
		config.Setting{Key: Owner, Title: "Your own messages", About: "Hand what you type on the phone of the account to the agent too.",
			Help: "Only on an account of the agent's own, in direct chats with people who may write to it. The agent reads it marked as " +
				"yours.", Default: false, Env: []string{"WHATSAPP_FORWARD_OWNER_MESSAGES"}},
		config.Setting{Key: ReadReceipts, Title: "Read receipts", About: "Mark the messages that the agent takes up as read.",
			Help: "People then see blue ticks, and a voice message shows as played once the agent heard it.", Default: false,
			Env: []string{"WHATSAPP_SEND_READ_RECEIPTS"}},
		config.Setting{Key: Longest, Title: "Longest message", About: "The most characters that one message holds.",
			Help: "A longer reply goes in parts. WhatsApp takes far longer messages, though they read badly on a phone.", Default: 4096,
			Counts: "characters", Least: config.Num(256), Most: config.Num(65536), Env: []string{"WHATSAPP_MAX_MESSAGE_LENGTH"},
			Advanced: true},
		config.Setting{Key: SendGap, Title: "Send gap", About: "The least time between two messages that the account sends.",
			Help:    "WhatsApp may shut out an account that sends fast, so the parts of a long reply keep this far apart.",
			Default: 300 * time.Millisecond, Unit: time.Millisecond, Zero: "None", Min: config.Bound(0),
			Env: []string{"WHATSAPP_CHUNK_DELAY_MS"}, Advanced: true},
		config.Setting{Key: SendTimeout, Title: "Send timeout", About: "How long sending one message may take before it counts as failed.",
			Help: "A message that failed is sent again later. Sending a large file takes longer.", Default: 2 * time.Minute,
			Min: config.Bound(5 * time.Second), Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "WhatsApp",
		About:    "An account linked as a device",
		Order:    40,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
