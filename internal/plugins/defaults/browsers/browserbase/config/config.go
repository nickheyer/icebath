package config

import browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"

const (
	Key       = browserconfig.Key + ".browserbase"
	APIKey    = Key + ".api_key"
	ProjectID = Key + ".project_id"
	BaseURL   = Key + ".base_url"
	// Paid session features dropped automatically if unsupported by the plan.
	AdvancedStealth = Key + ".advanced_stealth"
	KeepAlive       = Key + ".keep_alive"
	Proxies         = Key + ".proxies"
	// Session timeout duration; zero uses the project default.
	SessionTimeout = Key + ".session_timeout"

	APIKeyEnv    = "BROWSERBASE_API_KEY"
	ProjectIDEnv = "BROWSERBASE_PROJECT_ID"
)

// DefaultBaseURL is the Browserbase API base URL.
const DefaultBaseURL = "https://api.browserbase.com"
