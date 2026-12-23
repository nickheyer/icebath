package config

import webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"

const (
	Key     = webconfig.Key + ".perplexity"
	APIKey  = Key + ".api_key"
	BaseURL = Key + ".base_url"

	// DefaultBaseURL is the default Perplexity API base URL.
	DefaultBaseURL = "https://api.perplexity.ai"
)
