package config

import webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"

const (
	Key        = webconfig.Key + ".parallel"
	APIKey     = Key + ".api_key"
	BaseURL    = Key + ".base_url"
	SearchMode = Key + ".search_mode"
	Headers    = Key + ".custom_headers"

	// DefaultBaseURL is the default Parallel API base URL.
	DefaultBaseURL = "https://api.parallel.ai"
)

// Supported Parallel search modes.
const (
	Agentic = "agentic"
	OneShot = "one-shot"
	Fast    = "fast"
)
