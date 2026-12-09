package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access LINE has: groups, names people call the account by, and ids LINE gives each person per account
var Shape = access.Shape{Env: "LINE", Groups: true, Mentions: true, ID: "a LINE user ID starting with U"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AccessToken, Title: "Access token", About: "Channel access token for your official account.",
			Help: "Create a long-lived token under Messaging API in the LINE Developers console.", Default: "",
			Secret: true, Env: []string{"LINE_CHANNEL_ACCESS_TOKEN"}},
		{Key: Secret, Title: "Channel secret", About: "Channel secret for verifying LINE webhook signatures.",
			Help: "Find it in your channel's Basic settings.", Default: "", Secret: true, Env: []string{"LINE_CHANNEL_SECRET"}},
		{Key: PublicURL, Title: "Public address", About: "Public HTTPS URL where LINE can reach icebath.",
			Help: "Append the webhook path and enter the result as Webhook URL in the console. LINE also uses this URL to download reply attachments.", Default: "", Empty: true, Starts: []string{"https://"},
			Env: []string{"LINE_PUBLIC_URL"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "LINE", gatewayconfig.Has{})...)
	settings = append(settings,
		config.Setting{Key: WebhookListen, Title: "Webhook listener", About: "Local address and port for LINE webhook requests.",
			Help:    "Forward requests from a public HTTPS URL through a tunnel or proxy. Leave empty to use /api/platforms/line/events on the built-in API.",
			Default: "127.0.0.1:8648", Empty: true, Env: []string{"LINE_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "Path for incoming LINE webhook requests.",
			Default: "/line/webhook", Starts: []string{"/"}, Env: []string{"LINE_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "LINE API base URL.", Default: DefaultBaseURL,
			Starts: []string{"http://", "https://"}, Env: []string{"LINE_BASE_URL"}, Advanced: true},
		config.Setting{Key: DataURL, Title: "File address", About: "API URL for downloading incoming attachments.",
			Default: DefaultDataURL, Starts: []string{"http://", "https://"}, Env: []string{"LINE_DATA_URL"}, Advanced: true},
		config.Setting{Key: SlowReply, Title: "Reply wait", About: "Send a retrieval button if a reply takes longer than this.",
			Help: "LINE allows free replies for one minute after a message. Tapping the button opens a new reply window to deliver a delayed answer without a paid push.", Default: 45 * time.Second, Empty: true,
			Min: config.Bound(time.Second), Max: config.Bound(50 * time.Second), Env: []string{"LINE_SLOW_RESPONSE_THRESHOLD"}, Advanced: true},
		config.Setting{Key: PendingText, Title: "Pending message", About: "Message shown with the retrieval button.",
			Default: "Still working. Tap below when you're ready to check.", Env: []string{"LINE_PENDING_TEXT"}, Advanced: true},
		config.Setting{Key: ButtonLabel, Title: "Button label", About: "Label for the reply retrieval button.",
			Help: "Maximum 20 characters.", Default: "View", Env: []string{"LINE_BUTTON_LABEL"}, Advanced: true},
		config.Setting{Key: DeliveredText, Title: "Delivered message", About: "Message shown if the reply was already delivered.",
			Default: "Already sent.", Env: []string{"LINE_DELIVERED_TEXT"}, Advanced: true},
		config.Setting{Key: InterruptedText, Title: "Interrupted message",
			About:   "Message shown if the reply was interrupted.",
			Default: "The reply was interrupted.", Env: []string{"LINE_INTERRUPTED_TEXT"}, Advanced: true},
		config.Setting{Key: ExpiredText, Title: "Expired message",
			About:   "Message shown if the reply has expired.",
			Default: "That request has expired. Send your message again.", Env: []string{"LINE_EXPIRED_TEXT"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "LINE",
		About:    "Your LINE official account",
		Order:    120,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
