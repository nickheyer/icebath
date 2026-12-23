package config

import webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"

const (
	Key     = webconfig.Key + ".tavily"
	APIKey  = Key + ".api_key"
	BaseURL = Key + ".base_url"

	// Default Tavily API base URL.
	DefaultBaseURL = "https://api.tavily.com"
)
