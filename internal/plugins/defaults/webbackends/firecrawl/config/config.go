package config

import (
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

const (
	Key    = webconfig.Key + ".firecrawl"
	APIKey = Key + ".api_key"
	APIURL = Key + ".api_url"

	// BrowserKey and TTL configure Firecrawl cloud browser sessions (minimum 1 second).
	BrowserKey = browserconfig.Key + ".firecrawl"
	TTL        = BrowserKey + ".ttl"

	// Environment variables referenced in setup instructions and error messages.
	APIKeyEnv = "FIRECRAWL_API_KEY"
	APIURLEnv = "FIRECRAWL_API_URL"
)

// Cloud is the default hosted Firecrawl API URL.
const Cloud = "https://api.firecrawl.dev"
