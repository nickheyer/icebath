package config

import browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"

const (
	Key = browserconfig.Key + ".firecrawl"
	// TTL is the Firecrawl browser session lifetime duration (minimum 1 second).
	TTL = Key + ".ttl"
)

// APIKeyEnv and APIURLEnv are environment variables shared with Firecrawl web search.
const (
	APIKeyEnv = "FIRECRAWL_API_KEY"
	APIURLEnv = "FIRECRAWL_API_URL"
)
