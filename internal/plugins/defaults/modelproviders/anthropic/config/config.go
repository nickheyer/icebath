package config

import providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"

const (
	Name    = "anthropic"
	Title   = "Anthropic"
	BaseURL = "https://api.anthropic.com"
)

// Account configuration field keys.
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
	// CustomHeadersEnv specifies extra request headers as newline-separated Name: Value pairs.
	CustomHeadersEnv = "ANTHROPIC_CUSTOM_HEADERS"
)
