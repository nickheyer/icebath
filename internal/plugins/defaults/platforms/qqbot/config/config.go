package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "qqbot"

// Settings each profile has for its bot on QQ
const (
	Key = gatewayconfig.Key + "." + Name
	// What the bot is registered as: its app id and the secret of the app. Without them a bot is made by a code scanned with QQ, and
	// what that gives is kept in the profile's folder
	AppID        = Key + ".app_id"
	ClientSecret = Key + ".client_secret"
	// The bot may write Markdown, which QQ grants bots one by one
	Markdown = Key + ".markdown"
	// The bot is still being tried out, on the servers QQ keeps for that
	Sandbox = Key + ".sandbox"
	// Addresses of QQ's: its API, the one of the servers for trying out, where the bot signs in, and where a bot is made by a code
	APIURL     = Key + ".api_url"
	SandboxURL = Key + ".sandbox_url"
	TokenURL   = Key + ".token_url"
	PortalURL  = Key + ".portal_url"
)

// Addresses of QQ's the settings name when nothing else is set
const (
	DefaultAPIURL     = "https://api.sgroup.qq.com"
	DefaultSandboxURL = "https://sandbox.api.sgroup.qq.com"
	DefaultTokenURL   = "https://bots.qq.com/app/getAppAccessToken"
	DefaultPortalURL  = "https://q.qq.com"
)
