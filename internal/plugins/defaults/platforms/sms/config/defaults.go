package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access text messages have: direct chats alone, with people known by their phone numbers
var Shape = access.Shape{Env: "SMS", ID: "a phone number with a plus sign and its country code"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AccountSID, Title: "Account", About: "Twilio account SID, starting with AC.",
			Help: "Find it on the Twilio console home page.", Default: "", Starts: []string{"AC"}, Env: []string{"TWILIO_ACCOUNT_SID"}},
		{Key: AuthToken, Title: "Token", About: "Twilio account auth token.", Default: "", Secret: true,
			Env: []string{"TWILIO_AUTH_TOKEN"}},
		{Key: PhoneNumber, Title: "Number", About: "Twilio number for outgoing messages.",
			Help: "Include + and the country code.", Default: "", Starts: []string{"+"},
			Env: []string{"TWILIO_PHONE_NUMBER"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "SMS", gatewayconfig.Has{Tier: gatewayconfig.TierMinimal})...)
	settings = append(settings,
		config.Setting{Key: WebhookURL, Title: "Webhook", About: "Public URL for incoming Twilio messages.",
			Help: "On your number's Twilio page, enter this URL under ‘A message comes in’. It must match exactly for signature verification.", Default: "", Empty: true, Starts: []string{"http://", "https://"},
			Env: []string{"SMS_WEBHOOK_URL"}},
		config.Setting{Key: WebhookListen, Title: "Webhook listener", About: "Local address and port for Twilio webhook requests.",
			Help:    "Forward requests from a public URL through a tunnel or proxy. Leave empty to use /api/platforms/sms/events on the built-in API.",
			Default: "127.0.0.1:8647", Empty: true, Env: []string{"SMS_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "Path for incoming Twilio webhook requests.",
			Default: "/sms/webhook", Starts: []string{"/"}, Env: []string{"SMS_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "Twilio API base URL.", Default: DefaultBaseURL,
			Starts: []string{"http://", "https://"}, Env: []string{"TWILIO_BASE_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "SMS",
		About:    "Text messages through a Twilio number",
		Order:    110,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
