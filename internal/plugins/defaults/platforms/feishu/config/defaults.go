package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Feishu has: group chats, names people call the bot by, other bots, and the ids Feishu gives people per app
var Shape = access.Shape{Env: "FEISHU", Groups: true, Mentions: true, Bots: true, ID: "an open id, which starts with ou_"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AppID, Title: "App id", About: "The id of the app that the bot belongs to.",
			Help: "It is under Credentials of your app in the Feishu or Lark developer console, and starts with cli_.", Default: "",
			Env: []string{"FEISHU_APP_ID"}},
		{Key: AppSecret, Title: "App secret", About: "The secret of the app.", Default: "", Secret: true, Env: []string{"FEISHU_APP_SECRET"}},
		{Key: Domain, Title: "Address", About: "The address of the open platform that the app is on.",
			Help: "Feishu is at " + FeishuDomain + " and Lark at " + LarkDomain + ".", Default: FeishuDomain,
			Starts: []string{"http://", "https://"}, Env: []string{"FEISHU_DOMAIN"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Feishu", gatewayconfig.Has{Reactions: true, ReactionsOn: true,
		Tier: gatewayconfig.TierMedium})...)
	settings = append(settings,
		config.Setting{Key: Comments, Title: "Document comments", About: "Answer comments on documents that name the bot.",
			Help:    "The answer is posted into the thread of the comment. The app needs leave to read and write the comments of documents.",
			Default: true, Env: []string{"FEISHU_COMMENTS"}},
		config.Setting{Key: Meetings, Title: "Meeting invitations", About: "Tell the agent when the bot is invited to a meeting.",
			Default: true, Env: []string{"FEISHU_MEETINGS"}},
		config.Setting{Key: Connection, Title: "Connection", About: "How the bot hears what people write.", Default: Socket,
			Env: []string{"FEISHU_CONNECTION_MODE"}, Advanced: true, Options: config.Options(
				config.Option{Value: Socket, Title: "Socket", About: "A connection the bot keeps open, which needs no public address"},
				config.Option{Value: Webhook, Title: "Webhook", About: "Posts that Feishu sends to a public address"},
			)},
		config.Setting{Key: EncryptKey, Title: "Encrypt key", About: "The key that Feishu encrypts and signs its posts with.",
			Help: "It is under Events and callbacks of your app. Posts are taken unencrypted when it is left out.", Default: "", Secret: true,
			Env: []string{"FEISHU_ENCRYPT_KEY"}, Advanced: true},
		config.Setting{Key: VerificationToken, Title: "Verification token", About: "The word that Feishu's posts carry to prove whose they are.",
			Default: "", Secret: true, Env: []string{"FEISHU_VERIFICATION_TOKEN"}, Advanced: true},
		config.Setting{Key: WebhookListen, Title: "Webhook port", About: "The address and port of this computer that takes Feishu's posts.",
			Help: "Feishu reaches only public addresses, so a tunnel or a proxy forwards to this one. With none, the API takes the posts " +
				"at /api/platforms/feishu/events.",
			Default: "127.0.0.1:8650", Zero: "None", Env: []string{"FEISHU_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "The path of the address that Feishu posts to.",
			Default: "/feishu/webhook", Starts: []string{"/"}, Env: []string{"FEISHU_WEBHOOK_PATH"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Feishu",
		About:    "A bot of yours in Feishu or Lark",
		Order:    130,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
