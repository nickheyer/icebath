package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Feishu has: group chats, names people call the bot by, other bots, and the ids Feishu gives people per app
var Shape = access.Shape{Env: "FEISHU", Groups: true, Mentions: true, Bots: true, ID: "an open ID starting with ou_"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AppID, Title: "App ID", About: "Bot application ID.",
			Help: "Find it under Credentials in the Feishu or Lark developer console. It starts with cli_.", Default: "",
			Env: []string{"FEISHU_APP_ID"}},
		{Key: AppSecret, Title: "App secret", About: "App secret.", Default: "", Secret: true, Env: []string{"FEISHU_APP_SECRET"}},
		{Key: Domain, Title: "Address", About: "Feishu or Lark API base URL.",
			Help: "Feishu is at " + FeishuDomain + " and Lark at " + LarkDomain + ".", Default: FeishuDomain,
			Starts: []string{"http://", "https://"}, Env: []string{"FEISHU_DOMAIN"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Feishu", gatewayconfig.Has{Reactions: true, ReactionsOn: true,
		Tier: gatewayconfig.TierMedium})...)
	settings = append(settings,
		config.Setting{Key: Comments, Title: "Document comments", About: "Reply to document comments that mention the bot.",
			Help:    "Replies appear in the comment thread. Requires permission to read and write document comments.",
			Default: true, Env: []string{"FEISHU_COMMENTS"}},
		config.Setting{Key: Meetings, Title: "Meeting invitations", About: "Tell the agent when the bot is invited to a meeting.",
			Default: true, Env: []string{"FEISHU_MEETINGS"}},
		config.Setting{Key: Connection, Title: "Connection", About: "How to receive incoming messages.", Default: Socket,
			Env: []string{"FEISHU_CONNECTION_MODE"}, Advanced: true, Options: config.Options(
				config.Option{Value: Socket, Title: "Socket", About: "Persistent connection, no public URL needed"},
				config.Option{Value: Webhook, Title: "Webhook", About: "Receive events at a public URL"},
			)},
		config.Setting{Key: EncryptKey, Title: "Encryption key", About: "Key for decrypting and verifying Feishu events.",
			Help: "Find it under Events and callbacks. Leave empty to accept unencrypted events.", Default: "", Secret: true,
			Env: []string{"FEISHU_ENCRYPT_KEY"}, Advanced: true},
		config.Setting{Key: VerificationToken, Title: "Verification token", About: "Token required to verify incoming events.",
			Default: "", Secret: true, Env: []string{"FEISHU_VERIFICATION_TOKEN"}, Advanced: true},
		config.Setting{Key: WebhookListen, Title: "Webhook listener", About: "Local address and port for Feishu webhook requests.",
			Help:    "Forward requests from a public URL through a tunnel or proxy. Leave empty to use /api/platforms/feishu/events on the built-in API.",
			Default: "127.0.0.1:8650", Empty: true, Env: []string{"FEISHU_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "Path for incoming Feishu webhook requests.",
			Default: "/feishu/webhook", Starts: []string{"/"}, Env: []string{"FEISHU_WEBHOOK_PATH"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Feishu",
		About:    "Your Feishu or Lark bot",
		Order:    130,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
