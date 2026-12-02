package config

import providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"

const (
	Name         = "anthropic"
	Title        = "Anthropic"
	BaseURL      = "https://api.anthropic.com"
	DefaultModel = "claude-haiku-4-5-20251001"
)

// Fields of an account, below its name
const (
	APIKey       = providerconfig.APIKeyField
	Token        = "token"
	OAuthToken   = "oauth_token"
	RefreshToken = "refresh_token"
	TokenExpires = "token_expires"
)

const (
	APIKeyEnv     = "ANTHROPIC_API_KEY"
	TokenEnv      = "ANTHROPIC_TOKEN"
	OAuthTokenEnv = "CLAUDE_CODE_OAUTH_TOKEN"
	BaseURLEnv    = "ANTHROPIC_BASE_URL"
	// Headers added to every request of the provider, one Name: Value a line, as Claude Code reads them
	CustomHeadersEnv = "ANTHROPIC_CUSTOM_HEADERS"
)
