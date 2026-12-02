package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "teams"

// Settings each profile has for its bot in Microsoft Teams
const (
	Key = gatewayconfig.Key + "." + Name
	// What the bot is registered as with Microsoft: its app id, the secret of the app, and the organisation it is registered in
	ClientID     = Key + ".client_id"
	ClientSecret = Key + ".client_secret"
	TenantID     = Key + ".tenant_id"
	// Address and port of this computer Teams' posts are taken on, and the path of the address
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	// Addresses of Microsoft's: where the bot signs in, where the keys Teams signs its posts with are published, the service chats not
	// heard from yet are written through, and the one files are put into the folders of channels through
	LoginURL   = Key + ".login_url"
	KeysURL    = Key + ".keys_url"
	ServiceURL = Key + ".service_url"
	GraphURL   = Key + ".graph_url"
)

// Microsoft's own addresses, which the profile's may stand in for
const (
	DefaultLoginURL   = "https://login.microsoftonline.com"
	DefaultKeysURL    = "https://login.botframework.com/v1/.well-known/keys"
	DefaultServiceURL = "https://smba.trafficmanager.net/teams/"
	DefaultGraphURL   = "https://graph.microsoft.com/v1.0"
)
