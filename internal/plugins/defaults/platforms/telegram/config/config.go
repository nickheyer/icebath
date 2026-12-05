package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "telegram"

// Settings each profile has for its Telegram bot
const (
	Key = gatewayconfig.Key + "." + Name
	// Token BotFather gave the bot
	Token = Key + ".token"
	// Address of the Bot API, Telegram's own unless a server of the user's stands in for it, and the address its files are read from,
	// either naming where the token goes as TokenMark
	BaseURL = Key + ".base_url"
	FileURL = Key + ".base_file_url"
	// Address Telegram posts the bot's messages to, which turns asking for them into being sent them
	WebhookURL = Key + ".webhook_url"
	// Address and port of this computer the posts are taken on, and the secret each post carries
	WebhookListen = Key + ".webhook_listen"
	WebhookSecret = Key + ".webhook_secret"
	// What was written to the bot while it was not connected is dropped as it connects, rather than answered
	DropPending = Key + ".drop_pending_updates"
	// Proxy the bot reaches Telegram through, in place of the profile's, the addresses of Telegram's servers tried where the name of the
	// Bot API can't be reached, whether more of them are asked of DNS over HTTPS then, and how long that may take
	Proxy         = Key + ".proxy_url"
	Fallbacks     = Key + ".fallback_ips"
	Discover      = Key + ".discover_ips"
	DiscoverLimit = Key + ".discover_timeout"
	// PhotoWait is how long icebath waits for more photos in a burst from a user, so the burst reaches the agent as a single message
	PhotoWait = Key + ".media_batch_delay"
	// The bot's profile says whether icebath runs, and the words it says that with
	Status        = Key + ".status_indicator"
	StatusOnline  = Key + ".status_online_text"
	StatusOffline = Key + ".status_offline_text"
	// A reply shows a preview of the first link in it
	Previews = Key + ".link_previews"
	// Topics the bot keeps in chats by name, each made in its chat when the chat has none of that name
	Topics = Key + ".topics"
	// A message written to the bot outside any topic of a direct chat is answered in a topic made for it
	AutoTopic = Key + ".auto_topic"
	// A topic of a direct chat takes the title of the session it talks to
	RenameTopics = Key + ".rename_topics"
	// A reply with a table, a task list, a block that folds or a formula is sent as Markdown that Telegram lays out itself
	Rich = Key + ".rich_messages"
	// The draft of such a reply shows it laid out too, while the reply is written
	RichDrafts = Key + ".rich_drafts"
	// Replies in Chinese, Japanese or Korean are sent that way as well, which some Telegram apps show garbled
	RichCJK = Key + ".rich_cjk"
	// How many commands the menu of the bot under the slash lists, and those it lists first, in their order
	MenuSize  = Key + ".menu_size"
	MenuFirst = Key + ".menu_first"
)

// Fields of one topic the bot keeps: what it is called, the chat it is in, the number of one that is there already, and how it looks
const (
	TopicName   = "name"
	TopicChat   = "chat"
	TopicThread = "thread"
	TopicColor  = "color"
	TopicIcon   = "icon"
)

// Colors Telegram gives the icon of a topic, by the names the settings know them under
var TopicColors = map[string]int{"blue": 7322096, "yellow": 16766590, "violet": 13338331, "green": 9367192, "rose": 16749490, "red": 16478047}

// Address of Telegram's own Bot API
const DefaultBaseURL = "https://api.telegram.org"

// What an address of the Bot API writes where the token goes
const TokenMark = "{token}"

// MenuMost is how many commands Telegram lists in a bot's menu.
const MenuMost = 100

// Addresses Telegram's own Bot API answers at, tried where its name can't be reached
var DefaultFallbacks = []string{"149.154.167.220", "149.154.166.110"}

// Commands the menu of the bot lists first, those a user reaches for most
var DefaultMenuFirst = []string{"help", "new", "stop", "status", "egress", "resume", "model", "approve", "deny", "queue", "steer", "background",
	"btw", "reasoning", "usage", "profile", "whoami"}
