package config

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines access control options for Cloud API direct chats identified by phone number.
var Shape = access.Shape{Env: "WHATSAPP_CLOUD", ID: "a phone number with its country code and no plus sign"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AccessToken, Title: "Access token", About: "Access token for your WhatsApp Business number.",
			Help:    "Use a permanent system user token from Meta Business Settings with the whatsapp_business_messaging permission.",
			Default: "", Secret: true, Env: []string{"WHATSAPP_CLOUD_ACCESS_TOKEN"}},
		{Key: PhoneNumberID, Title: "Number ID", About: "Phone number ID, distinct from the phone number itself.",
			Help: "Find it on your Meta app's WhatsApp API Setup page.", Default: "",
			Env: []string{"WHATSAPP_CLOUD_PHONE_NUMBER_ID"}},
		{Key: AppSecret, Title: "App secret", About: "Meta app secret for verifying webhook signatures.",
			Help:    "Find it under App settings, Basic. Incoming requests are rejected without it.",
			Default: "", Secret: true, Env: []string{"WHATSAPP_CLOUD_APP_SECRET"}},
		{Key: VerifyToken, Title: "Verification token", About: "Token of your choice for webhook verification.",
			Help: "Enter the same token in Verify token on your Meta app's Webhooks page.", Default: "", Secret: true,
			Env: []string{"WHATSAPP_CLOUD_VERIFY_TOKEN"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "WhatsApp Business", gatewayconfig.Has{Reactions: true, Quotes: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: Template, Title: "Template", About: "Approved template to send more than 24 hours after the last incoming message.",
			Help:    "WhatsApp requires a template after 24 hours. Queued replies are sent when the user responds. Enter the template name from WhatsApp Manager.",
			Default: "", Empty: true, Env: []string{"WHATSAPP_CLOUD_TEMPLATE_NAME"}},
		config.Setting{Key: TemplateLanguage, Title: "Template language",
			About: "Approved language code for the template.",
			Help:  "Use the code shown in WhatsApp Manager.", Default: "en_US",
			Env: []string{"WHATSAPP_CLOUD_TEMPLATE_LANGUAGE"}},
		config.Setting{Key: TemplateReply, Title: "Include reply",
			About:   "Insert the start of the queued reply into the template variable.",
			Help:    "Requires a template with exactly one text variable. WhatsApp rejects mismatched variables.",
			Default: false, Env: []string{"WHATSAPP_CLOUD_TEMPLATE_REPLY"}},
		config.Setting{Key: Previews, Title: "Link previews", About: "Show a preview of the first link in a message.", Default: true,
			Env: []string{"WHATSAPP_CLOUD_LINK_PREVIEWS"}},
		config.Setting{Key: WebhookListen, Title: "Webhook listener", About: "Local address and port for Meta webhook requests.",
			Help:    "Forward requests from a public HTTPS URL through a tunnel or proxy. Leave empty to use /api/platforms/whatsappcloud/events on the built-in API.",
			Default: "127.0.0.1:8646", Empty: true, Env: []string{"WHATSAPP_CLOUD_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "Path for incoming Meta webhook requests.",
			Default: DefaultPath, Starts: []string{"/"}, Env: []string{"WHATSAPP_CLOUD_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: HealthPath, Title: "Health path", About: "Path for webhook health checks.",
			Help:    "Available to the tunnel or proxy on the webhook listener only, not through the built-in API.",
			Default: DefaultHealth, Starts: []string{"/"}, Env: []string{"WHATSAPP_CLOUD_HEALTH_PATH"}, Advanced: true},
		config.Setting{Key: BusinessID, Title: "Business account ID",
			About:   "Restrict incoming requests to this WhatsApp Business account ID.",
			Help:    "Find it in WhatsApp Manager. Requests for other accounts are rejected.",
			Default: "", Empty: true, Env: []string{"WHATSAPP_CLOUD_WABA_ID"}, Advanced: true},
		config.Setting{Key: AppID, Title: "App ID", About: "Numeric ID of your Meta app.",
			Help:    "Shown at the top of App settings > Basic. Messaging works without it.",
			Default: "", Empty: true, Env: []string{"WHATSAPP_CLOUD_APP_ID"}, Advanced: true},
		config.Setting{Key: APIVersion, Title: "API version", About: "Graph API version.",
			Default: DefaultVersion, Starts: []string{"v"}, Env: []string{"WHATSAPP_CLOUD_API_VERSION"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "Graph API base URL.", Default: DefaultBaseURL,
			Starts: []string{"http://", "https://"}, Env: []string{"WHATSAPP_CLOUD_BASE_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "WhatsApp Business",
		About:    "WhatsApp Business through the Meta Cloud API",
		Order:    45,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
