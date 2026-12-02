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
		{Key: AccountSID, Title: "Account", About: "The SID of your Twilio account, which starts with AC.",
			Help: "It is on the first page of the Twilio console.", Default: "", Starts: []string{"AC"}, Env: []string{"TWILIO_ACCOUNT_SID"}},
		{Key: AuthToken, Title: "Token", About: "The auth token of your Twilio account.", Default: "", Secret: true,
			Env: []string{"TWILIO_AUTH_TOKEN"}},
		{Key: PhoneNumber, Title: "Number", About: "The Twilio number that text messages are sent from.",
			Help: "With a plus sign and the country code, such as +15551234567.", Default: "", Starts: []string{"+"},
			Env: []string{"TWILIO_PHONE_NUMBER"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "SMS", gatewayconfig.Has{Tier: gatewayconfig.TierMinimal})...)
	settings = append(settings,
		config.Setting{Key: WebhookURL, Title: "Webhook", About: "The public address that Twilio posts your text messages to.",
			Help: "Type the same address into A message comes in on the page of your number in the Twilio console. Twilio signs each post " +
				"over this address.", Default: "", Zero: "Address posted to", Starts: []string{"http://", "https://"},
			Env: []string{"SMS_WEBHOOK_URL"}},
		config.Setting{Key: WebhookListen, Title: "Webhook port", About: "The address and port of this computer that takes Twilio's posts.",
			Help: "Twilio reaches only public addresses, so a tunnel or a proxy forwards to this one. With none, the API takes the posts " +
				"at /api/platforms/sms/events.",
			Default: "127.0.0.1:8647", Zero: "None", Env: []string{"SMS_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "The path of the address that Twilio posts to.",
			Default: "/sms/webhook", Starts: []string{"/"}, Env: []string{"SMS_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "The address of Twilio's API.", Default: DefaultBaseURL,
			Starts: []string{"http://", "https://"}, Env: []string{"TWILIO_BASE_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "SMS",
		About:    "Text messages through a Twilio number",
		Order:    110,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
