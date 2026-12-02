package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access the Cloud API has: direct chats alone, with people known by their phone numbers
var Shape = access.Shape{Env: "WHATSAPP_CLOUD", ID: "a phone number with its country code and no plus sign"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AccessToken, Title: "Access token", About: "The token that lets icebath send from your WhatsApp Business number.",
			Help:    "A permanent token of a system user in Meta Business Settings, with the whatsapp business messaging permission.",
			Default: "", Secret: true, Env: []string{"WHATSAPP_CLOUD_ACCESS_TOKEN"}},
		{Key: PhoneNumberID, Title: "Number id", About: "The id of your number, which is not the phone number itself.",
			Help: "It is on the API Setup page of WhatsApp in your Meta app.", Default: "",
			Env: []string{"WHATSAPP_CLOUD_PHONE_NUMBER_ID"}},
		{Key: AppSecret, Title: "App secret", About: "The secret of your Meta app, which proves that a post comes from Meta.",
			Help:    "It is under App settings, Basic. Without it no post is taken, as none can be told from a forged one.",
			Default: "", Secret: true, Env: []string{"WHATSAPP_CLOUD_APP_SECRET"}},
		{Key: VerifyToken, Title: "Verify token", About: "A word of your choice that Meta repeats when you set the address up.",
			Help: "Type the same word into Verify token on the Webhooks page of your Meta app.", Default: "", Secret: true,
			Env: []string{"WHATSAPP_CLOUD_VERIFY_TOKEN"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "WhatsApp Business", gatewayconfig.Has{Reactions: true, Quotes: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: Template, Title: "Template", About: "The approved template sent once a day passed since the person last wrote.",
			Help: "WhatsApp takes nothing else then, and the replies held for them go once they write back. Name it as WhatsApp Manager " +
				"lists it.",
			Default: "", Zero: "None", Env: []string{"WHATSAPP_CLOUD_TEMPLATE_NAME"}},
		config.Setting{Key: TemplateLanguage, Title: "Template language",
			About: "The code of the language the template was approved in, such as en.",
			Help:  "As WhatsApp Manager lists it, such as en_US, es or pt_BR.", Default: "en_US",
			Env: []string{"WHATSAPP_CLOUD_TEMPLATE_LANGUAGE"}},
		config.Setting{Key: TemplateReply, Title: "Reply in template",
			About:   "Put the start of the held reply into the one variable of the template.",
			Help:    "Only for a template whose text holds one variable, as WhatsApp refuses a template given more than it has.",
			Default: false, Env: []string{"WHATSAPP_CLOUD_TEMPLATE_REPLY"}},
		config.Setting{Key: Previews, Title: "Link previews", About: "Show a preview of the first link in a message.", Default: true,
			Env: []string{"WHATSAPP_CLOUD_LINK_PREVIEWS"}},
		config.Setting{Key: WebhookListen, Title: "Webhook port", About: "The address and port of this computer that takes Meta's posts.",
			Help: "Meta reaches only public addresses over https, so a tunnel or a proxy forwards to this one. With none, the API takes " +
				"the posts at /api/platforms/whatsappcloud/events.",
			Default: "127.0.0.1:8646", Zero: "None", Env: []string{"WHATSAPP_CLOUD_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "The path of the address that Meta posts to.",
			Default: DefaultPath, Starts: []string{"/"}, Env: []string{"WHATSAPP_CLOUD_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: HealthPath, Title: "Health path", About: "The path of the address that answers whether Meta's posts are taken.",
			Help:    "A tunnel or a proxy in front of the address asks here. It is served at the webhook port alone, not through the API.",
			Default: DefaultHealth, Starts: []string{"/"}, Env: []string{"WHATSAPP_CLOUD_HEALTH_PATH"}, Advanced: true},
		config.Setting{Key: BusinessID, Title: "Business account id",
			About:   "The id of your WhatsApp Business account, whose posts alone are taken.",
			Help:    "It is on the WhatsApp Manager page of your Meta business. A post that names another account is not taken.",
			Default: "", Zero: "Any account", Env: []string{"WHATSAPP_CLOUD_WABA_ID"}, Advanced: true},
		config.Setting{Key: APIVersion, Title: "API version", About: "The version of the Graph API that is called.",
			Default: DefaultVersion, Starts: []string{"v"}, Env: []string{"WHATSAPP_CLOUD_API_VERSION"}, Advanced: true},
		config.Setting{Key: BaseURL, Title: "Address", About: "The address of the Graph API.", Default: DefaultBaseURL,
			Starts: []string{"http://", "https://"}, Env: []string{"WHATSAPP_CLOUD_BASE_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "WhatsApp Business",
		About:    "A business number on Meta's Cloud API",
		Order:    45,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
