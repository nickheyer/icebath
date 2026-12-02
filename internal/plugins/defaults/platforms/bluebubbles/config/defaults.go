package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access iMessage has: group chats, and people known by phone numbers and email addresses
var Shape = access.Shape{Env: "BLUEBUBBLES", Groups: true, Mentions: true,
	ID: "a phone number with a plus sign and its country code, or an email address"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: ServerURL, Title: "Server", About: "The address of the BlueBubbles server on your Mac.",
			Help: "Such as http://192.168.1.20:1234. It is shown in the BlueBubbles server app.", Default: "",
			Starts: []string{"http://", "https://"}, Env: []string{"BLUEBUBBLES_SERVER_URL"}},
		{Key: Password, Title: "Password", About: "The password of the BlueBubbles server.", Default: "", Secret: true,
			Env: []string{"BLUEBUBBLES_PASSWORD"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "iMessage", gatewayconfig.Has{Reactions: true, Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: WebhookListen, Title: "Webhook port", About: "The address and port of this computer that takes the server's posts.",
			Help: "The Mac must reach it, so name an address of your network when the server runs on another computer. With none, the " +
				"API takes the posts at the address Webhook names.",
			Default: "127.0.0.1:8645", Zero: "None", Env: []string{"BLUEBUBBLES_WEBHOOK_LISTEN"}},
		config.Setting{Key: WebhookURL, Title: "Webhook", About: "The address that the server posts to, when it is not this computer's own.",
			Help: "Set it when a tunnel or a proxy stands between the Mac and icebath.", Default: "", Zero: "This computer's",
			Starts: []string{"http://", "https://"}, Env: []string{"BLUEBUBBLES_WEBHOOK_URL"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "The path of the address that the server posts to.",
			Default: "/bluebubbles-webhook", Starts: []string{"/"}, Env: []string{"BLUEBUBBLES_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: ReadReceipts, Title: "Read receipts", About: "Mark the messages that arrive as read on your Mac.",
			Help:    "Only a BlueBubbles server with its Private API turned on can, and people then see that their message was read.",
			Default: true, Env: []string{"BLUEBUBBLES_SEND_READ_RECEIPTS"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "iMessage",
		About:    "Messages through a BlueBubbles server on your Mac",
		Order:    70,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
