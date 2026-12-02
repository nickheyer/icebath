package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Telegram has: groups, names people call the bot by, other bots, and numbers for ids
var Shape = access.Shape{Env: "TELEGRAM", Groups: true, Mentions: true, Bots: true, ID: "a number, which @userinfobot tells you"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Token, Title: "Token", About: "The token that BotFather gave your bot.",
			Help: "Write to @BotFather in Telegram and send /newbot to make a bot and get its token.", Default: "", Secret: true,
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
		config.Setting{Key: Rich, Title: "Rich replies", About: "Send a reply with a table, a task list or a formula for Telegram to lay out.",
			Help: "Such a reply then shows a real table. Turned off, a table is shown as a block of plain text.", Default: false,
			Env: []string{"TELEGRAM_RICH_MESSAGES"}},
		config.Setting{Key: RichDrafts, Title: "Rich drafts", About: "Lay out the draft of a reply as well, while the reply is written.",
			Help: "It needs Rich replies. Turned off, the draft of such a reply shows as plain text until the reply is posted.", Default: false,
			Env: []string{"TELEGRAM_RICH_DRAFTS"}, Advanced: true},
		config.Setting{Key: RichCJK, Title: "Rich CJK text", About: "Lay out replies in Chinese, Japanese and Korean too.",
			Help:    "Some Telegram apps show such text garbled inside a laid out reply, so it is sent the plain way unless this is on.",
			Default: false, Env: []string{"TELEGRAM_RICH_CJK"}, Advanced: true},
		config.Setting{Key: AutoTopic, Title: "New topics", About: "Answer a message written outside any topic of a direct chat in a new topic.",
			Help:    "Each talk then has a topic and a session of its own. The bot needs Threaded Mode, which /topic in the chat explains.",
			Default: false, Env: []string{"TELEGRAM_AUTO_TOPIC"}},
		config.Setting{Key: RenameTopics, Title: "Topic names", About: "Name a topic of a direct chat after the session that the topic talks to.",
			Help: "A topic that you named yourself, or that is listed under Kept topics, keeps the name it has.", Default: true,
			Env: []string{"TELEGRAM_RENAME_TOPICS"}},
		config.Setting{Key: Topics, Title: "Kept topics",
			About: "Topics that the bot keeps in a chat, each made when the chat has none of that name.",
			Help: "A delivery reaches one as telegram, the chat and the name of the topic with colons between. Chat rules give one " +
				"instructions and skills.", Default: []any{}, Advanced: true, Entry: &config.Entry{Noun: "topic", Fields: []config.Setting{
				{Key: TopicName, Title: "Name", About: "What the topic is called in the chat.", Default: "", Need: true},
				{Key: TopicChat, Title: "Chat", About: "The id of the chat that the topic is in.",
					Help: "A direct chat, where the bot needs Threaded Mode, or a group with topics where the bot manages topics.", Default: "",
					Need: true, Picks: gatewayconfig.PickChatOf(Name)},
				{Key: TopicThread, Title: "Topic number",
					About:   "The number of a topic that is there already and that the bot did not make.",
					Help:    "Leave it out for a topic that the bot makes. The number is the last part of a link to a message of the topic.",
					Default: "", Zero: "Made when missing"},
				{Key: TopicColor, Title: "Color", About: "The color of the icon of a topic that the bot makes.", Default: "",
					Options: config.Options(
						config.Option{Value: "", Title: "Telegram picks", About: "Whatever color Telegram gives the topic"},
						config.Option{Value: "blue", Title: "Blue"},
						config.Option{Value: "yellow", Title: "Yellow"},
						config.Option{Value: "violet", Title: "Violet"},
						config.Option{Value: "green", Title: "Green"},
						config.Option{Value: "rose", Title: "Rose"},
						config.Option{Value: "red", Title: "Red"},
					)},
				{Key: TopicIcon, Title: "Emoji", About: "The id of a custom emoji that a topic the bot makes has as an icon.", Default: "",
					Zero: "None"},
			}}},
		config.Setting{Key: MenuSize, Title: "Menu size", About: "The most commands that the menu of the bot lists under the slash.",
			Help: "Telegram lists 100 at most. A command the menu leaves out still runs when it is typed.", Default: 60, Counts: "commands",
			Least: config.Num(1), Most: config.Num(100), Env: []string{"TELEGRAM_MENU_SIZE"}, Advanced: true},
		config.Setting{Key: MenuFirst, Title: "Menu order", About: "Commands that the menu of the bot lists first, in this order.",
			Help: "Each is a command without its slash. The others follow in the order icebath gives them.", Default: DefaultMenuFirst,
			Zero: "As icebath gives", Entry: &config.Entry{Noun: "command"}, Env: []string{"TELEGRAM_MENU_FIRST"}, Advanced: true},
		config.Setting{Key: WebhookURL, Title: "Webhook", About: "The address that Telegram posts your bot's messages to.",
			Help: "Set it when a tunnel or a proxy forwards to icebath, such as https://bot.example.com/telegram. Without it icebath asks " +
				"Telegram for new messages.", Default: "", Zero: "Asks Telegram", Starts: []string{"https://"},
			Env: []string{"TELEGRAM_WEBHOOK_URL"}, Advanced: true},
		config.Setting{Key: WebhookListen, Title: "Webhook port", About: "The address and port of this computer that takes the posts.",
			Help: "A tunnel or a proxy forwards the address Webhook names to this one. With none, the API takes the posts at " +
				"/api/platforms/telegram/events.",
			Default: "127.0.0.1:8443", Zero: "None", Env: []string{"TELEGRAM_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookSecret, Title: "Webhook secret", About: "A secret that every post from Telegram must carry.",
			Help: "Letters, digits, dashes and underscores. A post without it is refused. Without one, icebath makes one each time the " +
				"bot connects.", Default: "", Zero: "Made by icebath", Secret: true, Env: []string{"TELEGRAM_WEBHOOK_SECRET"}, Advanced: true},
		config.Setting{Key: DropPending, Title: "Skip missed messages",
			About:   "Leave unanswered what was written to the bot while icebath was not running.",
			Help:    "Telegram keeps what people write for a day while nobody takes it. Turned on, all of that is dropped as the bot connects.",
			Default: false, Env: []string{"TELEGRAM_DROP_PENDING_UPDATES"}, Advanced: true},
		config.Setting{Key: Status, Title: "Online status", About: "Say in the profile of the bot whether icebath is running.",
			Help:    "Telegram shows it as the short description of the bot, set as the bot connects and again as icebath stops.",
			Default: false, Env: []string{"TELEGRAM_STATUS_INDICATOR"}, Advanced: true},
		config.Setting{Key: StatusOnline, Title: "Online words", About: "What the profile of the bot says while icebath runs.",
			Default: "Online", Advanced: true},
		config.Setting{Key: StatusOffline, Title: "Offline words", About: "What the profile of the bot says once icebath stopped.",
			Default: "Offline", Advanced: true},
		config.Setting{Key: Proxy, Title: "Proxy", About: "The proxy that the bot reaches Telegram through.",
			Help:    "Such as socks5://127.0.0.1:1080 or http://proxy.example.com:3128. Without one, the proxy of the profile is used.",
			Default: "", Zero: "Profile proxy", Starts: []string{"http://", "https://", "socks5://", "socks5h://"},
			Env: []string{"TELEGRAM_PROXY"}, Advanced: true},
		config.Setting{Key: Fallbacks, Title: "Fallback addresses",
			About:   "Addresses of the servers of Telegram tried when api.telegram.org can't be reached.",
			Help:    "Where Telegram is blocked or its name does not resolve, the bot tries those that Look up addresses finds, then these.",
			Default: DefaultFallbacks, Zero: "None", Entry: &config.Entry{Noun: "address"}, Env: []string{"TELEGRAM_FALLBACK_IPS"},
			Advanced: true},
		config.Setting{Key: Discover, Title: "Look up addresses",
			About: "Ask DNS over HTTPS for more addresses of Telegram when api.telegram.org can't be reached.",
			Help: "Google and Cloudflare are asked where the Bot API answers, so a name this network blocks or answers falsely is " +
				"no obstacle.", Default: true, Env: []string{"TELEGRAM_DISCOVER_IPS"}, Advanced: true},
		config.Setting{Key: DiscoverLimit, Title: "Look up limit",
			About: "How long asking DNS over HTTPS for addresses of Telegram may take.", Default: 5 * time.Second,
			Min: config.Bound(time.Second), Env: []string{"TELEGRAM_DISCOVER_TIMEOUT"}, Advanced: true},
		config.Setting{Key: PhotoWait, Title: "Photo wait",
			About: "How long photos sent one after another are waited for, to go on as one message.",
			Help:  "Each photo starts the wait again, and a text sent right after them goes with them.", Default: 800 * time.Millisecond,
			Unit: time.Millisecond, Zero: "Each goes alone", Min: config.Bound(0), Env: []string{"TELEGRAM_MEDIA_BATCH_DELAY"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "The address of the Bot API that the bot talks to.",
			Help: "Change it only for a Bot API server of your own, which takes bigger files. Write {token} where the token goes, else /bot " +
				"and the token are added.", Default: DefaultBaseURL, Starts: []string{"http://", "https://"},
			Env: []string{"TELEGRAM_BASE_URL"}, Advanced: true},
		config.Setting{Key: FileURL, Title: "File address", About: "The address that the files of the Bot API are read from.",
			Help: "Such as http://127.0.0.1:8081/file/bot{token}, {token} standing where the token goes, which is added at the end without " +
				"it.", Default: "", Zero: "Follows Address", Starts: []string{"http://", "https://"}, Env: []string{"TELEGRAM_BASE_FILE_URL"},
			Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Telegram",
		About:    "A bot of yours on Telegram",
		Order:    10,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
