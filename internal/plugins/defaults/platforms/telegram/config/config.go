package config

import (
	"sync"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Name is the platform identifier recorded on Telegram sessions.
const Name = "telegram"

// Configuration keys for a profile's Telegram bot.
const (
	Key = gatewayconfig.Key + "." + Name
	// Bot token issued by @BotFather.
	Token = Key + ".token"
	// Custom Bot API and file download base URLs; optional TokenMark marks where the token is inserted.
	BaseURL = Key + ".base_url"
	FileURL = Key + ".base_file_url"
	// Public webhook URL for incoming updates; leave empty to use long polling.
	WebhookURL = Key + ".webhook_url"
	// Local webhook listener address and required secret token header value.
	WebhookListen = Key + ".webhook_listen"
	WebhookSecret = Key + ".webhook_secret"
	// Discard pending updates queued while the bot was offline.
	DropPending = Key + ".drop_pending_updates"
	// Proxy override, fallback Bot API IPv4 addresses, and DNS-over-HTTPS discovery settings.
	Proxy         = Key + ".proxy_url"
	Fallbacks     = Key + ".fallback_ips"
	Discover      = Key + ".discover_ips"
	DiscoverLimit = Key + ".discover_timeout"
	// PhotoWait is how long consecutive photos are batched before dispatching a single message.
	PhotoWait = Key + ".media_batch_delay"
	// TextWait caps how long a text waits for its sender's next text or media before dispatching, 0 sending texts at once.
	TextWait = Key + ".text_batch_delay"
	// Bot short-description status indicator settings.
	Status        = Key + ".status_indicator"
	StatusOnline  = Key + ".status_online_text"
	StatusOffline = Key + ".status_offline_text"
	// Enable link previews in replies.
	Previews = Key + ".link_previews"
	// Managed forum topics created and maintained in configured chats.
	Topics = Key + ".topics"
	// Automatically create a topic for new direct-message conversations.
	AutoTopic = Key + ".auto_topic"
	// Sync direct-chat topic names with session titles.
	RenameTopics = Key + ".rename_topics"
	// Send replies with tables, task lists, spoilers, or math via Telegram rich messages.
	Rich = Key + ".rich_messages"
	// Stream rich formatting in message drafts when Rich is enabled.
	RichDrafts = Key + ".rich_drafts"
	// Allow rich formatting for CJK replies.
	RichCJK = Key + ".rich_cjk"
	// Maximum slash-menu commands and priority command ordering.
	MenuSize  = Key + ".menu_size"
	MenuFirst = Key + ".menu_first"
	// Keep the reply quote on replies split across several messages.
	AnchorSplit = Key + ".anchor_split"
	// Host folder where a self-hosted Bot API server's file storage is mounted.
	LocalRoot = Key + ".local_bot_api_root"
)

// Field keys for managed topic entries.
const (
	TopicName   = "name"
	TopicChat   = "chat"
	TopicThread = "thread"
	TopicColor  = "color"
	TopicIcon   = "icon"
)

// TopicColors returns the map from color names to Telegram forum topic icon color codes.
var TopicColors = sync.OnceValue(func() map[string]int {
	return map[string]int{"blue": 7322096, "yellow": 16766590, "violet": 13338331, "green": 9367192, "rose": 16749490, "red": 16478047}
})

// DefaultBaseURL is the official Telegram Bot API base URL.
const DefaultBaseURL = "https://api.telegram.org"

// TokenMark is the placeholder in custom BaseURL/FileURL values replaced by the bot token.
const TokenMark = "{token}"

// MenuMost is the maximum number of commands Telegram allows in a bot menu.
const MenuMost = 100

// DefaultFallbacks lists known public IPv4 addresses for api.telegram.org.
var DefaultFallbacks = []string{"149.154.167.220", "149.154.166.110"}

// DefaultMenuFirst lists priority commands placed at the top of the Telegram bot menu.
var DefaultMenuFirst = []string{"help", "new", "stop", "status", "egress", "resume", "model", "approve", "deny", "queue", "steer", "background",
	"btw", "reasoning", "usage", "profile", "whoami"}
