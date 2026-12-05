package config

import webconfig "github.com/nickheyer/icebath/v2/internal/web/config"

const (
	Key        = webconfig.Key + ".parallel"
	APIKey     = Key + ".api_key"
	BaseURL    = Key + ".base_url"
	SearchMode = Key + ".search_mode"
	Headers    = Key + ".custom_headers"

	// DefaultBaseURL is the API address when the setting is empty
	DefaultBaseURL = "https://api.parallel.ai"
)

// The API's search modes.
const (
	Agentic = "agentic"
	OneShot = "one-shot"
	Fast    = "fast"
)
