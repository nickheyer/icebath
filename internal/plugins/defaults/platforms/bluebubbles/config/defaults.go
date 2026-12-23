package config

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines iMessage access rules: group chats and contacts identified by phone number or email address.
var Shape = access.Shape{Env: "BLUEBUBBLES", Groups: true, Mentions: true,
	ID: "a phone number with a plus sign and its country code, or an email address"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: ServerURL, Title: "Server", About: "BlueBubbles server URL on your Mac.",
			Help: "Find it in the BlueBubbles server app.", Default: "",
			Starts: []string{"http://", "https://"}, Env: []string{"BLUEBUBBLES_SERVER_URL"}},
		{Key: Password, Title: "Password", About: "BlueBubbles server password.", Default: "", Secret: true,
			Env: []string{"BLUEBUBBLES_PASSWORD"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "iMessage", gatewayconfig.Has{Reactions: true, Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: WebhookListen, Title: "Webhook listener", About: "Local address and port for BlueBubbles webhook requests.",
			Help:    "Use a network address your Mac can reach. Leave empty to receive requests through the built-in API at the configured Webhook URL.",
			Default: "127.0.0.1:8645", Empty: true, Env: []string{"BLUEBUBBLES_WEBHOOK_LISTEN"}},
		config.Setting{Key: WebhookURL, Title: "Webhook", About: "External URL for BlueBubbles webhook requests.",
			Help: "Set when using a tunnel or proxy between your Mac and icebath.", Default: "", Empty: true,
			Starts: []string{"http://", "https://"}, Env: []string{"BLUEBUBBLES_WEBHOOK_URL"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "Path for incoming webhook requests.",
			Default: "/bluebubbles-webhook", Starts: []string{"/"}, Env: []string{"BLUEBUBBLES_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: ReadReceipts, Title: "Read receipts", About: "Mark incoming messages as read on your Mac.",
			Help:    "Requires the BlueBubbles Private API. Senders can see when their messages are read.",
			Default: true, Env: []string{"BLUEBUBBLES_SEND_READ_RECEIPTS"}, Advanced: true},
	)
	rules := access.Settings(Key, Shape)
	for i := range rules {
		if rules[i].Key == accessconfig.Of(Key, accessconfig.MentionWords) {
			rules[i].Default = wakeWords()
		}
	}
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "iMessage",
		About:    "Messages through a BlueBubbles server on your Mac",
		Order:    70,
		Settings: gatewayconfig.Private(slices.Concat(settings, rules)),
	}})
}
