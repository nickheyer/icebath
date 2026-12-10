package config

import webconfig "github.com/nickheyer/icebath/v2/internal/web/config"

const (
	Key    = webconfig.Key + ".firecrawl"
	APIKey = Key + ".api_key"
	APIURL = Key + ".api_url"

	// Environment variables referenced in setup instructions and error messages.
	APIKeyEnv = "FIRECRAWL_API_KEY"
	APIURLEnv = "FIRECRAWL_API_URL"
)

// Cloud is the default hosted Firecrawl API URL.
const Cloud = "https://api.firecrawl.dev"
