package config

const (
	Name         = "xai"
	XAIName      = Name
	Title        = "xAI"
	XAITitle     = Title
	BaseURL      = "https://api.x.ai/v1"
	XAIBaseURL   = BaseURL
	OAuthBaseURL = BaseURL
)

const (
	APIKeyEnv  = "XAI_API_KEY"
	BaseURLEnv = "XAI_BASE_URL"
)

// IcebathBaseURLEnv overrides the provider base URL for direct xAI requests.
const IcebathBaseURLEnv = "ICEBATH_XAI_BASE_URL"

// Domain is xAI's domain: a borrowed xAI credential is sent only to it or a host under it.
const Domain = "x.ai"

// Account field keys for xAI OAuth credentials.
const (
	AccessToken  = "access_token"
	RefreshToken = "refresh_token"
	IDToken      = "id_token"
	// TokenEndpoint stores the discovered OAuth token refresh endpoint.
	TokenEndpoint = "token_endpoint"
	LastRefresh   = "last_refresh"
)

// Refresh timeout setting key and env override.
const (
	RefreshTimeout    = "refresh_timeout"
	RefreshTimeoutEnv = "ICEBATH_XAI_REFRESH_TIMEOUT_SECONDS"
)
