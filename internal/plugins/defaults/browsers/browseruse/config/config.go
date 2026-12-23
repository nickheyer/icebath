package config

import browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"

const (
	Key    = browserconfig.Key + ".browser_use"
	APIKey = Key + ".api_key"
	// APIKeyEnv is the environment variable for the Browser Use API key.
	APIKeyEnv = "BROWSER_USE_API_KEY"
)
