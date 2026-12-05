package config

import webconfig "github.com/nickheyer/icebath/v2/internal/web/config"

const (
	Key    = webconfig.Key + ".keenable"
	APIKey = Key + ".api_key"

	// The key's environment variable, which the setup texts mention
	APIKeyEnv = "KEENABLE_API_KEY"
)
