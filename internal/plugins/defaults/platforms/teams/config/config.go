package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded on Teams sessions.
const Name = "teams"

// Configuration keys for a profile's Microsoft Teams bot.
const (
	Key = gatewayconfig.Key + "." + Name
	// Azure app registration credentials and optional single-tenant ID.
	ClientID     = Key + ".client_id"
	ClientSecret = Key + ".client_secret"
	TenantID     = Key + ".tenant_id"
	// Local webhook listener address and path.
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	// Microsoft authentication, JWKS, default Bot Framework service, and Graph API base URLs.
	LoginURL   = Key + ".login_url"
	KeysURL    = Key + ".keys_url"
	ServiceURL = Key + ".service_url"
	GraphURL   = Key + ".graph_url"
)

// Default Microsoft endpoint URLs used when not overridden in settings.
const (
	DefaultLoginURL   = "https://login.microsoftonline.com"
	DefaultKeysURL    = "https://login.botframework.com/v1/.well-known/keys"
	DefaultServiceURL = "https://smba.trafficmanager.net/teams/"
	DefaultGraphURL   = "https://graph.microsoft.com/v1.0"
)
