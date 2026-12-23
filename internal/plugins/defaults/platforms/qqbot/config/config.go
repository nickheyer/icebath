package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the QQ platform identifier.
const Name = "qqbot"

// QQ bot configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// Bot credentials; auto-provisioned via QR bind and cached locally if unset.
	AppID        = Key + ".app_id"
	ClientSecret = Key + ".client_secret"
	// Enables Markdown replies when the bot has QQ permission.
	Markdown = Key + ".markdown"
	// Uses QQ sandbox API servers.
	Sandbox = Key + ".sandbox"
	// QQ API, sandbox, OAuth token, and QR bind portal URLs.
	APIURL     = Key + ".api_url"
	SandboxURL = Key + ".sandbox_url"
	TokenURL   = Key + ".token_url"
	PortalURL  = Key + ".portal_url"
)

// Default QQ service URLs.
const (
	DefaultAPIURL     = "https://api.sgroup.qq.com"
	DefaultSandboxURL = "https://sandbox.api.sgroup.qq.com"
	DefaultTokenURL   = "https://bots.qq.com/app/getAppAccessToken"
	DefaultPortalURL  = "https://q.qq.com"
)
