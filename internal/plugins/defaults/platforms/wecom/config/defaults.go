package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access the bot has: group chats, where it is sent only what names it, and the ids an organisation gives its people
var Shape = access.Shape{Env: "WECOM", Groups: true, ID: "the user id your organisation gives a person"}

// What of access the organisation's apps have: chats with one person alone, known by the ids the organisation gives its people
var CallbackShape = access.Shape{Env: "WECOM_CALLBACK", ID: "the user id your organisation gives a person"}

func Register(cfg *config.Config) {
	bot := []config.Setting{
		{Key: BotID, Title: "Bot id", About: "The id of your bot in WeCom.",
			Help:    "Leave it and the secret out to make a bot here: icebath then shows an address whose code you scan with WeCom.",
			Default: "", Zero: "Made here", Env: []string{"WECOM_BOT_ID"}},
		{Key: Secret, Title: "Secret", About: "The secret of the bot.", Default: "", Secret: true, Zero: "Made here", Env: []string{"WECOM_SECRET"}},
	}
	// WeCom shows a reply live in the one stream it has for each message a person sends, which its people expect
	bot = append(bot, gatewayconfig.Common(Name, "WeCom", gatewayconfig.Has{Off: true, Tier: gatewayconfig.TierLow,
		Display: map[string]any{gatewayconfig.LeafStreaming: true}})...)
	bot = append(bot,
		config.Setting{Key: SocketURL, Title: "Address", About: "The address of the socket that the bot hears on.", Default: DefaultSocketURL,
			Starts: []string{"ws://", "wss://"}, Env: []string{"WECOM_WEBSOCKET_URL"}, Advanced: true},
		config.Setting{Key: TextWait, Title: "Text wait", About: "How long to wait for the rest of a message that WeCom sends in parts.",
			Help:    "WeCom sends a long message, and a file with words, in parts that are taken as one message.",
			Default: 600 * time.Millisecond, Zero: "No wait", Min: config.Bound(0), Advanced: true},
		config.Setting{Key: LongTextWait, Title: "Long text wait", About: "How long to wait after a part that filled a whole message of WeCom's.",
			Help:    "WeCom cuts a long message into parts of about 4000 characters.",
			Default: 2 * time.Second, Zero: "No wait", Min: config.Bound(0), Advanced: true},
	)
	app := []config.Setting{
		{Key: CorpID, Title: "Organisation id", About: "The id of your organisation in WeCom.",
			Help: "It is under My company in the WeCom admin console.", Default: "", Env: []string{"WECOM_CALLBACK_CORP_ID"}},
		{Key: CorpSecret, Title: "App secret", About: "The secret of the app.", Default: "", Secret: true,
			Env: []string{"WECOM_CALLBACK_CORP_SECRET"}},
		{Key: AgentID, Title: "App number", About: "The number of the app in your organisation, which WeCom calls the agent id.",
			Default: "", Env: []string{"WECOM_CALLBACK_AGENT_ID"}},
		{Key: Token, Title: "Token", About: "The token that WeCom signs the posts it sends with.",
			Help:    "Set it with the key below under Receive messages of the app, where WeCom also asks for the public address of this app.",
			Default: "", Secret: true, Env: []string{"WECOM_CALLBACK_TOKEN"}},
		{Key: AESKey, Title: "Encoding key", About: "The key that WeCom encrypts the posts it sends with.", Default: "", Secret: true,
			Env: []string{"WECOM_CALLBACK_ENCODING_AES_KEY"}},
	}
	app = append(app, gatewayconfig.Common(CallbackName, "WeCom app", gatewayconfig.Has{Tier: gatewayconfig.TierLow})...)
	app = append(app,
		config.Setting{Key: Listen, Title: "Webhook port", About: "The address and port of this computer that takes WeCom's posts.",
			Help: "WeCom reaches only public addresses, so a tunnel or a proxy forwards to this one. With none, the API takes the posts " +
				"at /api/platforms/wecomcallback/events.",
			Default: "127.0.0.1:8645", Zero: "None", Env: []string{"WECOM_CALLBACK_LISTEN"}, Advanced: true},
		config.Setting{Key: Path, Title: "Webhook path", About: "The path of the address that WeCom posts to.",
			Default: "/wecom/callback", Starts: []string{"/"}, Env: []string{"WECOM_CALLBACK_PATH"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "The address of WeCom's API.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"WECOM_CALLBACK_API_URL"}, Advanced: true},
		config.Setting{Key: Apps, Title: "More apps", About: "Other apps of yours whose messages WeCom posts to the same address.",
			Help:    "Each takes what the app above takes. A reply goes out through the app that the person last wrote to.",
			Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "app", Name: "App name", Fields: []config.Setting{
				{Key: AppCorpID, Title: "Organisation id", About: "The id of the organisation in WeCom.", Default: "", Need: true},
				{Key: AppCorpSecret, Title: "App secret", About: "The secret of the app.", Default: "", Secret: true, Need: true},
				{Key: AppAgentID, Title: "App number", About: "The number of the app, which WeCom calls the agent id.", Default: "", Need: true},
				{Key: AppToken, Title: "Token", About: "The token that WeCom signs the posts of the app with.", Default: "", Secret: true,
					Need: true},
				{Key: AppAESKey, Title: "Encoding key", About: "The key that WeCom encrypts the posts of the app with.", Default: "",
					Secret: true, Need: true},
			}}},
	)
	cfg.Register(config.Sections{
		{
			Key:      Key,
			Parent:   gatewayconfig.Key,
			Title:    "WeCom",
			About:    "A bot of yours in WeCom",
			Order:    150,
			Settings: slices.Concat(bot, access.Settings(Key, Shape)),
		},
		{
			Key:      CallbackKey,
			Parent:   gatewayconfig.Key,
			Title:    "WeCom app",
			About:    "Apps of your organisation in WeCom",
			Order:    151,
			Settings: slices.Concat(app, access.Settings(CallbackKey, CallbackShape)),
		},
	})
}
