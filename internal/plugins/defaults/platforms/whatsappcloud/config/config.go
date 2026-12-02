package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "whatsapp_cloud"

// Settings each profile has for its WhatsApp Business number on Meta's Cloud API
const (
	Key = gatewayconfig.Key + "." + Name
	// Token that lets the profile send from the number, and the id of the number
	AccessToken   = Key + ".access_token"
	PhoneNumberID = Key + ".phone_number_id"
	// Secret of the Meta app, which signs every post of Meta's, and the word Meta proves it is Meta with when the address is set up
	AppSecret   = Key + ".app_secret"
	VerifyToken = Key + ".verify_token"
	// Template sent once the person last wrote more than a day ago, the code of its language, and whether the start of the reply that
	// waits fills its variable
	Template         = Key + ".template_name"
	TemplateLanguage = Key + ".template_language"
	TemplateReply    = Key + ".template_reply"
	// A message shows a preview of the first link in it
	Previews = Key + ".link_previews"
	// Address and port of this computer Meta's posts are taken on, the path of the address, and the path that answers whether they are
	// taken
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	HealthPath    = Key + ".health_path"
	// Id of the WhatsApp Business account the number is of, whose posts alone are taken; those of any account when empty
	BusinessID = Key + ".waba_id"
	// Version of the Graph API, and where it is
	APIVersion = Key + ".api_version"
	BaseURL    = Key + ".base_url"
)

const (
	DefaultBaseURL = "https://graph.facebook.com"
	DefaultVersion = "v23.0"
	// Where Meta's posts are taken, and where whatever watches the address asks whether they are
	DefaultPath   = "/whatsapp/webhook"
	DefaultHealth = "/health"
)
