package config

import (
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines WeCom bot access rules: group chats (mention-gated) and organization user IDs.
var Shape = access.Shape{Env: "WECOM", Groups: true, ID: "a user ID from your organization"}

// CallbackShape defines WeCom app access rules: direct chats identified by organization user IDs.
var CallbackShape = access.Shape{Env: "WECOM_CALLBACK", ID: "a user ID from your organization"}

func Register(cfg *config.Config) {
	// A bot made from a QR scan keeps its ID and secret in bot.json in the chat app's folder.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "gateway/" + Name + "/bot.json"}}})
	bot := []config.Setting{
		{Key: BotID, Title: "Bot ID", About: "WeCom bot ID.",
			Help:    "To create a bot, leave the ID and secret empty, then scan the code with WeCom.",
			Default: "", Empty: true, Env: []string{"WECOM_BOT_ID"}},
		{Key: Secret, Title: "Secret", About: "Bot secret.", Default: "", Secret: true, Empty: true, Env: []string{"WECOM_SECRET"}},
	}
	// WeCom streams replies in place for each incoming message.
	bot = append(bot, gatewayconfig.Common(Name, "WeCom", gatewayconfig.Has{Off: true, Tier: gatewayconfig.TierLow,
		Display: map[string]any{gatewayconfig.LeafStreaming: true}})...)
	bot = append(bot,
		config.Setting{Key: SocketURL, Title: "Address", About: "WebSocket URL for incoming messages.", Default: DefaultSocketURL,
			Starts: []string{"ws://", "wss://"}, Env: []string{"WECOM_WEBSOCKET_URL"}, Advanced: true},
		config.Setting{Key: TextWait, Title: "Message grouping delay", About: "Wait this long to combine message parts.",
			Help:    "Groups message parts together and keeps attachments with their text.",
			Default: 600 * time.Millisecond, Min: config.Bound(0), Advanced: true},
		config.Setting{Key: LongTextWait, Title: "Long-message delay", About: "Wait this long after receiving a full-length message part.",
			Help:    "WeCom splits long messages into roughly 4,000-character parts.",
			Default: 2 * time.Second, Min: config.Bound(0), Advanced: true},
	)
	app := []config.Setting{
		{Key: CorpID, Title: "Organization ID", About: "WeCom organization ID.",
			Help: "Find it under My company in the WeCom admin console.", Default: "", Env: []string{"WECOM_CALLBACK_CORP_ID"}},
		{Key: CorpSecret, Title: "App secret", About: "App secret.", Default: "", Secret: true,
			Env: []string{"WECOM_CALLBACK_CORP_SECRET"}},
		{Key: AgentID, Title: "Agent ID", About: "Agent ID for the app in your organization.",
			Default: "", Env: []string{"WECOM_CALLBACK_AGENT_ID"}},
		{Key: Token, Title: "Token", About: "Token for verifying WeCom request signatures.",
			Help:    "Set this token, the encryption key, and the public URL under the app's Receive messages settings.",
			Default: "", Secret: true, Env: []string{"WECOM_CALLBACK_TOKEN"}},
		{Key: AESKey, Title: "Encryption key", About: "Key for decrypting incoming WeCom requests.", Default: "", Secret: true,
			Env: []string{"WECOM_CALLBACK_ENCODING_AES_KEY"}},
	}
	app = append(app, gatewayconfig.Common(CallbackName, "WeCom app", gatewayconfig.Has{Tier: gatewayconfig.TierLow})...)
	app = append(app,
		config.Setting{Key: Listen, Title: "Webhook listener", About: "Local address and port for WeCom webhook requests.",
			Help:    "Forward requests from a public URL through a tunnel or proxy. Leave empty to use /api/platforms/wecomcallback/events on the built-in API.",
			Default: "127.0.0.1:8651", Empty: true, Env: []string{"WECOM_CALLBACK_LISTEN"}, Advanced: true},
		config.Setting{Key: Path, Title: "Webhook path", About: "Path for incoming WeCom webhook requests.",
			Default: "/wecom/callback", Starts: []string{"/"}, Env: []string{"WECOM_CALLBACK_PATH"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "WeCom API base URL.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"WECOM_CALLBACK_API_URL"}, Advanced: true},
		config.Setting{Key: Apps, Title: "Additional apps", About: "Additional WeCom apps using the same webhook URL.",
			Help:    "Each needs the same credentials as the primary app. Replies use the app the user last messaged.",
			Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "app", Name: "App name", Fields: []config.Setting{
				{Key: AppCorpID, Title: "Organization ID", About: "WeCom organization ID.", Default: "", Need: true},
				{Key: AppCorpSecret, Title: "App secret", About: "App secret.", Default: "", Secret: true, Need: true},
				{Key: AppAgentID, Title: "Agent ID", About: "WeCom agent ID for this app.", Default: "", Need: true},
				{Key: AppToken, Title: "Token", About: "Token for verifying this app's request signatures.", Default: "", Secret: true,
					Need: true},
				{Key: AppAESKey, Title: "Encryption key", About: "Key for decrypting this app's requests.", Default: "",
					Secret: true, Need: true},
			}}},
	)
	cfg.Register(config.Sections{
		{
			Key:      Key,
			Parent:   gatewayconfig.Key,
			Title:    "WeCom",
			About:    "Your WeCom bot",
			Order:    150,
			Settings: gatewayconfig.Private(slices.Concat(bot, access.Settings(Key, Shape))),
		},
		{
			Key:      CallbackKey,
			Parent:   gatewayconfig.Key,
			Title:    "WeCom app",
			About:    "Your organization's WeCom apps",
			Order:    151,
			Settings: gatewayconfig.Private(slices.Concat(app, access.Settings(CallbackKey, CallbackShape))),
		},
	})
}
