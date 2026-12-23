package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded on WhatsApp Business sessions.
const Name = "whatsapp_cloud"

// Configuration keys for WhatsApp Business on Meta Cloud API.
const (
	Key = gatewayconfig.Key + "." + Name
	// Access token and phone number ID for Graph API requests.
	AccessToken   = Key + ".access_token"
	PhoneNumberID = Key + ".phone_number_id"
	// Meta app secret for webhook signature verification and verification token for webhook setup.
	AppSecret   = Key + ".app_secret"
	VerifyToken = Key + ".verify_token"
	// Re-engagement template sent after the 24-hour window expires, its language code, and whether to pass queued reply text as a variable.
	Template         = Key + ".template_name"
	TemplateLanguage = Key + ".template_language"
	TemplateReply    = Key + ".template_reply"
	// Render link previews for URLs in outgoing messages.
	Previews = Key + ".link_previews"
	// Local webhook listener address, webhook URL path, and health check URL path.
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	HealthPath    = Key + ".health_path"
	// Optional WhatsApp Business account ID filter; empty accepts events for any WABA on the app.
	BusinessID = Key + ".waba_id"
	// Optional numeric Meta app ID.
	AppID = Key + ".app_id"
	// Graph API version and base URL.
	APIVersion = Key + ".api_version"
	BaseURL    = Key + ".base_url"
)

const (
	DefaultBaseURL = "https://graph.facebook.com"
	DefaultVersion = "v23.0"
	// Default webhook and health check paths.
	DefaultPath   = "/whatsapp/webhook"
	DefaultHealth = "/health"
)
