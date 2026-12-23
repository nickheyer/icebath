package config

import webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"

const (
	Key    = webconfig.Key + ".keenable"
	APIKey = Key + ".api_key"

	// APIKeyEnv is the environment variable for the Keenable API key.
	APIKeyEnv = "KEENABLE_API_KEY"
)
