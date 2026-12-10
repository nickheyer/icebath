package config

const (
	Name    = "qwen-oauth"
	Title   = "Qwen OAuth"
	BaseURL = "https://portal.qwen.ai/v1"
)

const (
	APIKeyEnv  = "QWEN_API_KEY"
	BaseURLEnv = "QWEN_BASE_URL"
)

// Account credential fields stored under the account name.
const (
	AccessToken  = "access_token"
	RefreshToken = "refresh_token"
	ResourceURL  = "resource_url"
	// Expiry stores token expiration in Unix milliseconds.
	Expiry = "expiry"
)
