package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Telegram has: groups, names people call the bot by, other bots, and numbers for ids
var Shape = access.Shape{Env: "TELEGRAM", Groups: true, Mentions: true, Bots: true, ID: "a numeric user ID from @userinfobot"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Token, Title: "Token", About: "Bot token from @BotFather.",
			Help: "Send /newbot to @BotFather in Telegram to create a bot and get its token.", Default: "", Secret: true,
			Env: []string{"TELEGRAM_BOT_TOKEN"}},
	}
	// Telegram's people see the work on a reply the high way, but for the lines of tool progress and the detail of a busy answer, and see
	// replies live, which its drafts show
	settings = append(settings, gatewayconfig.Common(Name, "Telegram", gatewayconfig.Has{Reactions: true, Silent: true, Quotes: true,
		Tier: gatewayconfig.TierHigh, Display: map[string]any{gatewayconfig.LeafProgress: gatewayconfig.ProgressOff,
			gatewayconfig.LeafBusyDetail: false, gatewayconfig.LeafStreaming: true}})...)
	settings = append(settings,
		config.Setting{Key: Previews, Title: "Link previews", About: "Show a preview of the first link in a reply.", Default: false,
			Env: []string{"TELEGRAM_LINK_PREVIEWS"}},
		config.Setting{Key: Rich, Title: "Rich replies", About: "Use Telegram's rich formatting for tables, task lists, and formulas.",
			Help: "Disable to display tables as plain text.", Default: false,
			Env: []string{"TELEGRAM_RICH_MESSAGES"}},
		config.Setting{Key: RichDrafts, Title: "Rich drafts", About: "Apply rich formatting while streaming a reply.",
			Help: "Requires Rich replies. Disable to show plain text drafts until the final reply is posted.", Default: false,
			Env: []string{"TELEGRAM_RICH_DRAFTS"}, Advanced: true},
		config.Setting{Key: RichCJK, Title: "Rich CJK text", About: "Use rich formatting for Chinese, Japanese, and Korean replies.",
			Help:    "Some Telegram apps cannot display rich CJK text correctly. Disable to use plain text for these languages.",
			Default: false, Env: []string{"TELEGRAM_RICH_CJK"}, Advanced: true},
		config.Setting{Key: AutoTopic, Title: "New topics", About: "Start a topic when replying to a new direct message.",
			Help:    "Each topic gets its own session. Requires Threaded Mode; use /topic for setup instructions.",
			Default: false, Env: []string{"TELEGRAM_AUTO_TOPIC"}},
		config.Setting{Key: RenameTopics, Title: "Topic names", About: "Use session titles as topic names in direct messages.",
			Help: "Preserves names you set manually or in Managed topics.", Default: true,
			Env: []string{"TELEGRAM_RENAME_TOPICS"}},
		config.Setting{Key: Topics, Title: "Managed topics",
			About: "Topics to create and maintain in each chat.",
			Help:  "Use telegram:chat:topic-name as a delivery destination. Set topic instructions and skills in Chat rules.", Default: []any{}, Advanced: true, Entry: &config.Entry{Noun: "topic", Fields: []config.Setting{
				{Key: TopicName, Title: "Name", About: "Topic name.", Default: "", Need: true},
				{Key: TopicChat, Title: "Chat", About: "Chat ID for this topic.",
					Help: "Use a direct chat with Threaded Mode enabled or a group where the bot can manage topics.", Default: "",
					Need: true, Picks: gatewayconfig.PickChatOf(Name)},
				{Key: TopicThread, Title: "Topic ID",
					About:   "ID of an existing topic to use.",
					Help:    "Leave empty to create a topic. Find an existing topic ID at the end of a link to one of its messages.",
					Default: "", Empty: true},
				{Key: TopicColor, Title: "Color", About: "Icon color for new topics.",
					Help: "Leave empty to let Telegram choose.", Default: "", Empty: true,
					Options: config.Options(
						config.Option{Value: "blue", Title: "Blue"},
						config.Option{Value: "yellow", Title: "Yellow"},
						config.Option{Value: "violet", Title: "Violet"},
						config.Option{Value: "green", Title: "Green"},
						config.Option{Value: "rose", Title: "Rose"},
						config.Option{Value: "red", Title: "Red"},
					)},
				{Key: TopicIcon, Title: "Emoji", About: "Custom emoji ID for new topic icons.", Default: "",
					Empty: true},
			}}},
		config.Setting{Key: MenuSize, Title: "Menu size", About: "Maximum commands in the slash menu.",
			Help: "Commands outside the menu still work when typed.", Default: 60, Counts: "commands",
			Least: config.Num(1), Most: config.Num(MenuMost), Env: []string{"TELEGRAM_MENU_SIZE"}, Advanced: true},
		config.Setting{Key: MenuFirst, Title: "Menu order", About: "Commands to list first in the menu.",
			Help: "Enter command names without slashes. Remaining commands follow in their default order.", Default: DefaultMenuFirst,
			Empty: true, Entry: &config.Entry{Noun: "command"}, Env: []string{"TELEGRAM_MENU_FIRST"}, Advanced: true},
		config.Setting{Key: WebhookURL, Title: "Webhook", About: "Public URL for incoming Telegram messages.",
			Help: "Set when forwarding requests through a tunnel or proxy. Leave empty to poll Telegram for messages.", Default: "",
			Empty: true, Starts: []string{"https://"},
			Env: []string{"TELEGRAM_WEBHOOK_URL"}, Advanced: true},
		config.Setting{Key: WebhookListen, Title: "Webhook listener", About: "Local address and port for webhook requests.",
			Help:    "Forward webhook requests here through a tunnel or proxy. Leave empty to use /api/platforms/telegram/events on the built-in API.",
			Default: "127.0.0.1:8443", Empty: true, Env: []string{"TELEGRAM_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookSecret, Title: "Webhook secret", About: "Secret required on incoming webhook requests.",
			Help: "Use letters, digits, dashes, and underscores. Requests without the secret are rejected. Leave empty to generate one on each connection.", Default: "", Empty: true, Secret: true, Env: []string{"TELEGRAM_WEBHOOK_SECRET"}, Advanced: true},
		config.Setting{Key: DropPending, Title: "Discard backlog",
			About:   "Discard messages received while icebath was offline.",
			Help:    "Telegram keeps pending messages for a day. Enable to discard them when the bot connects.",
			Default: false, Env: []string{"TELEGRAM_DROP_PENDING_UPDATES"}, Advanced: true},
		config.Setting{Key: Status, Title: "Online status", About: "Show whether icebath is running in the bot's profile.",
			Help:    "Updates the bot's short description on connection and shutdown.",
			Default: false, Env: []string{"TELEGRAM_STATUS_INDICATOR"}, Advanced: true},
		config.Setting{Key: StatusOnline, Title: "Online description", About: "Bot description while icebath is running.",
			Default: "Online", Advanced: true},
		config.Setting{Key: StatusOffline, Title: "Offline description", About: "Bot description after icebath stops.",
			Default: "Offline", Advanced: true},
		config.Setting{Key: Proxy, Title: "Proxy", About: "Proxy for Telegram connections.",
			Help: "Leave empty to use the profile's proxy.", Default: "", Empty: true,
			Starts: []string{"http://", "https://", "socks5://", "socks5h://"},
			Env:    []string{"TELEGRAM_PROXY"}, Advanced: true},
		config.Setting{Key: Fallbacks, Title: "Fallback addresses",
			About:   "Fallback IP addresses when api.telegram.org is unreachable.",
			Help:    "If Telegram is blocked or DNS fails, try addresses from DNS lookup first, then these.",
			Default: DefaultFallbacks, Empty: true, Entry: &config.Entry{Noun: "address"}, Env: []string{"TELEGRAM_FALLBACK_IPS"},
			Advanced: true},
		config.Setting{Key: Discover, Title: "DNS lookup",
			About: "Find fallback Telegram addresses using DNS over HTTPS.",
			Help:  "Use Google and Cloudflare DNS to resolve the Bot API when local DNS is blocked or returns incorrect results.", Default: false, Env: []string{"TELEGRAM_DISCOVER_IPS"}, Advanced: true},
		config.Setting{Key: DiscoverLimit, Title: "Lookup timeout",
			About: "Maximum time for a DNS lookup.", Default: 5 * time.Second,
			Min: config.Bound(time.Second), Env: []string{"TELEGRAM_DISCOVER_TIMEOUT"}, Advanced: true},
		config.Setting{Key: PhotoWait, Title: "Photo grouping delay",
			About: "Wait this long to group consecutive photos into one message.",
			Help:  "Each photo resets the timer. Text sent immediately afterward joins the same message.", Default: 800 * time.Millisecond,
			Unit: time.Millisecond, Min: config.Bound(0), Env: []string{"TELEGRAM_MEDIA_BATCH_DELAY"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "Bot API base URL.",
			Help: "Set for a self-hosted Bot API server that supports larger files. Use {token} as a placeholder, or /bot and the token will be appended.", Default: DefaultBaseURL, Starts: []string{"http://", "https://"},
			Env: []string{"TELEGRAM_BASE_URL"}, Advanced: true},
		config.Setting{Key: FileURL, Title: "File address", About: "Base URL for downloading Bot API files.",
			Help: "Leave empty to derive it from Address. Use {token} as a placeholder, or the token will be appended.", Default: "",
			Empty: true, Starts: []string{"http://", "https://"}, Env: []string{"TELEGRAM_BASE_FILE_URL"},
			Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Telegram",
		About:    "Your Telegram bot",
		Order:    10,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
