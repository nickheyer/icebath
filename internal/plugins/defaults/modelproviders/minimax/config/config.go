package config

const (
	GlobalName    = "minimax"
	GlobalTitle   = "MiniMax"
	GlobalBaseURL = "https://api.minimax.io/anthropic"
)

const (
	CNName    = "minimax-cn"
	CNTitle   = "MiniMax (China)"
	CNBaseURL = "https://api.minimaxi.com/anthropic"
)

const (
	OAuthName    = "minimax-oauth"
	OAuthTitle   = "MiniMax (OAuth)"
	OAuthBaseURL = "https://api.minimax.io/anthropic"
)

const (
	GlobalAPIKeyEnv  = "MINIMAX_API_KEY"
	GlobalBaseURLEnv = "MINIMAX_BASE_URL"
	CNAPIKeyEnv      = "MINIMAX_CN_API_KEY"
	CNBaseURLEnv     = "MINIMAX_CN_BASE_URL"
)

// Anthropic-compatible model listing endpoints.
const (
	GlobalModelsURL = GlobalBaseURL + "/v1/models"
	CNModelsURL     = CNBaseURL + "/v1/models"
	OAuthModelsURL  = OAuthBaseURL + "/v1/models"
)

// MiniMax OAuth portals and client settings for global and China regions.
const (
	OAuthPortal    = "https://api.minimax.io"
	OAuthCNPortal  = "https://api.minimaxi.com"
	OAuthCNBaseURL = "https://api.minimaxi.com/anthropic"
	OAuthClientID  = "78257093-7e40-4613-99e0-527b14b39113"
	OAuthScope     = "group_id profile model.completion"
)

// Account configuration fields for MiniMax OAuth.
const (
	AccessToken  = "access_token"
	RefreshToken = "refresh_token"
	// Access token expiration timestamp in Unix milliseconds.
	Expiry = "expiry"
	// OAuth portal URL, client ID, region, and inference base URL.
	Portal   = "portal_base_url"
	Client   = "client_id"
	Region   = "region"
	Endpoint = "base_url"
)
