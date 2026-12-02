package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access LINE has: groups, names people call the account by, and ids LINE gives each person per account
var Shape = access.Shape{Env: "LINE", Groups: true, Mentions: true, ID: "a user id that starts with U, which LINE gives each person"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AccessToken, Title: "Access token", About: "The channel access token of your official account.",
			Help: "Issue a long-lived one on the Messaging API tab of your channel in the LINE Developers console.", Default: "",
			Secret: true, Env: []string{"LINE_CHANNEL_ACCESS_TOKEN"}},
		{Key: Secret, Title: "Channel secret", About: "The channel secret, which proves that a post comes from LINE.",
			Help: "It is on the Basic settings tab of your channel.", Default: "", Secret: true, Env: []string{"LINE_CHANNEL_SECRET"}},
		{Key: PublicURL, Title: "Public address", About: "The public address that LINE reaches this computer at.",
			Help: "Such as https://bot.example.com. Type it with the webhook path after it into Webhook URL in the console. Files of a " +
				"reply are served under it for LINE to fetch.", Default: "", Zero: "None", Starts: []string{"https://"},
			Env: []string{"LINE_PUBLIC_URL"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "LINE", gatewayconfig.Has{})...)
	settings = append(settings,
		config.Setting{Key: WebhookListen, Title: "Webhook port", About: "The address and port of this computer that takes LINE's posts.",
			Help: "LINE reaches only public addresses over https, so a tunnel or a proxy forwards to this one. With none, the API takes " +
				"the posts at /api/platforms/line/events.",
			Default: "127.0.0.1:8648", Zero: "None", Env: []string{"LINE_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "The path of the address that LINE posts to.",
			Default: "/line/webhook", Starts: []string{"/"}, Env: []string{"LINE_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "The address of LINE's API.", Default: DefaultBaseURL,
			Starts: []string{"http://", "https://"}, Env: []string{"LINE_BASE_URL"}, Advanced: true},
		config.Setting{Key: DataURL, Title: "File address", About: "The address that the files people send are read from.",
			Default: DefaultDataURL, Starts: []string{"http://", "https://"}, Env: []string{"LINE_DATA_URL"}, Advanced: true},
		config.Setting{Key: SlowReply, Title: "Slow reply wait", About: "How long a reply may take before a button to fetch it is sent.",
			Help: "LINE answers for free within a minute of a message. A slower reply then waits behind the button, which answers for free " +
				"again once pressed, rather than being pushed at a cost.", Default: 45 * time.Second, Zero: "Never",
			Min: config.Bound(0), Max: config.Bound(50 * time.Second), Env: []string{"LINE_SLOW_RESPONSE_THRESHOLD"}, Advanced: true},
		config.Setting{Key: PendingText, Title: "Slow reply text", About: "The message sent with the button when a reply is slow.",
			Default: "🤔 Still thinking. Tap below to fetch the answer when it's ready.", Env: []string{"LINE_PENDING_TEXT"}, Advanced: true},
		config.Setting{Key: ButtonLabel, Title: "Fetch button", About: "The label of the button that fetches a slow reply.",
			Help: "LINE shows at most 20 characters of it.", Default: "Get answer", Env: []string{"LINE_BUTTON_LABEL"}, Advanced: true},
		config.Setting{Key: DeliveredText, Title: "Already sent text", About: "The answer to a press of the button once the reply was given.",
			Default: "Already replied ✅", Env: []string{"LINE_DELIVERED_TEXT"}, Advanced: true},
		config.Setting{Key: InterruptedText, Title: "Stopped reply text",
			About:   "The answer to a press of the button once the reply stopped without an answer.",
			Default: "The reply stopped before it was finished.", Env: []string{"LINE_INTERRUPTED_TEXT"}, Advanced: true},
		config.Setting{Key: ExpiredText, Title: "Lost reply text",
			About:   "The answer to a press of the button once the reply is no longer kept.",
			Default: "That request has expired. Send your message again.", Env: []string{"LINE_EXPIRED_TEXT"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "LINE",
		About:    "An official account of yours on LINE",
		Order:    120,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
