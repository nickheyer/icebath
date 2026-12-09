package config

import (
	"slices"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access WhatsApp has: groups, names people call the account by, and phone numbers for ids
var Shape = access.Shape{Env: "WHATSAPP", Groups: true, Mentions: true, ID: "a phone number with its country code and no plus sign"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: PhoneNumber, Title: "Number", About: "Phone number of the WhatsApp account to link.",
			Help: "Include + and the country code. Enter the code shown by icebath under Linked devices in WhatsApp on your phone.", Default: "", Env: []string{"WHATSAPP_PHONE_NUMBER"}},
		{Key: Mode, Title: "Account", About: "Choose which chats receive replies.", Default: ModeBot,
			Env: []string{"WHATSAPP_MODE"}, Private: true, Options: config.Options(
				config.Option{Value: ModeBot, Title: "Bot", About: "Respond to incoming messages"},
				config.Option{Value: ModeSelf, Title: "Personal", About: "Only respond to your self-chat"},
			)},
	}
	settings = append(settings, gatewayconfig.Common(Name, "WhatsApp", gatewayconfig.Has{Reactions: true, Quotes: true,
		Tier: gatewayconfig.TierMedium})...)
	settings = append(settings,
		config.Setting{Key: ReplyPrefix, Title: "Reply prefix", About: "Text to add before each reply in your self-chat.",
			Help:    "Distinguishes agent replies from your messages. Use \\n for a line break.",
			Default: DefaultHeading, Empty: true, Env: []string{"WHATSAPP_REPLY_PREFIX"}},
		config.Setting{Key: Owner, Title: "Forward own messages", About: "Forward messages you send from the linked phone to the agent.",
			Help: "Applies in Bot mode to direct chats with allowed users. Messages are marked as yours.", Default: false, Env: []string{"WHATSAPP_FORWARD_OWNER_MESSAGES"}},
		config.Setting{Key: ReadReceipts, Title: "Read receipts", About: "Mark messages as read when the agent processes them.",
			Help: "Shows blue ticks for read messages and marks processed voice messages as played.", Default: false,
			Env: []string{"WHATSAPP_SEND_READ_RECEIPTS"}},
		config.Setting{Key: Longest, Title: "Message length", About: "Maximum characters per message.",
			Help: "Longer replies are split for easier reading on a phone.", Default: 4096,
			Counts: "characters", Least: config.Num(256), Most: config.Num(65536), Env: []string{"WHATSAPP_MAX_MESSAGE_LENGTH"},
			Advanced: true},
		config.Setting{Key: SendGap, Title: "Send delay", About: "Minimum delay between outgoing messages.",
			Help:    "Spaces out long replies to avoid sending too quickly and triggering account restrictions.",
			Default: 300 * time.Millisecond, Unit: time.Millisecond, Min: config.Bound(0),
			Env: []string{"WHATSAPP_CHUNK_DELAY_MS"}, Advanced: true},
		config.Setting{Key: SendTimeout, Title: "Send timeout", About: "Maximum time to send a message.",
			Help: "Failed messages are retried later. Large files may need a longer timeout.", Default: 2 * time.Minute,
			Min: config.Bound(5 * time.Second), Advanced: true},
		config.Setting{Key: WebVersion, Title: "Web version", About: "WhatsApp Web build to present when linking and connecting.",
			Help: "Three numbers separated by dots. Leave empty to use the current build.", Default: "", Empty: true,
			Env: []string{"WHATSAPP_WEB_VERSION"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "WhatsApp",
		About:    "Your linked WhatsApp account",
		Order:    40,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
	// A build that is no build is refused on write, as the device could not connect with it. A value written as a reference to a variable
	// is judged by what the variable gives, and one to a variable that is not set reads as no pin
	cfg.Guard(WebVersion, config.Guard{Check: func(values *config.Config, _ string, value any) error {
		text := cast.ToString(values.Expanded(value))
		if config.Referencing(text) {
			return nil
		}
		_, _, err := Version(text)
		return err
	}})
}
