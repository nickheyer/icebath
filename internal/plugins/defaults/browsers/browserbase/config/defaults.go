package config

import (
	"time"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: browserconfig.Key,
		Title:  "Browserbase",
		About:  "Cloud browsers with stealth, proxies and long sessions",
		Order:  20,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Browserbase API key.", Help: "Get a key at browserbase.com. Set Project as well.", Default: "",
				Env: []string{APIKeyEnv}, Secret: true},
			{Key: ProjectID, Title: "Project", About: "Browserbase project ID for browser sessions.",
				Help: "Find the ID in the project settings on browserbase.com.", Default: "", Env: []string{ProjectIDEnv}, Private: true},
			{Key: Proxies, Title: "Proxies", About: "Route browser traffic through residential proxies.",
				Help: "Skipped automatically if your plan does not support proxies.", Default: true, Env: []string{"BROWSERBASE_PROXIES"}},
			{Key: KeepAlive, Title: "Keepalive", About: "Keep a browser session open between steps.",
				Help: "Skipped automatically if your plan does not support persistent sessions.", Default: true, Env: []string{"BROWSERBASE_KEEP_ALIVE"}},
			{Key: AdvancedStealth, Title: "Stealth", About: "Use Browserbase advanced stealth.",
				Help: "Requires a plan with advanced stealth.", Default: false, Env: []string{"BROWSERBASE_ADVANCED_STEALTH"}},
			{Key: SessionTimeout, Title: "Timeout", About: "Maximum browser session duration.",
				Help: "Leave empty to use the project's limit.", Default: time.Duration(0), Empty: true,
				Env: []string{"BROWSERBASE_SESSION_TIMEOUT", browserconfig.SessionTimeoutEnv}, Advanced: true},
			{Key: BaseURL, Title: "Base URL", About: "Browserbase API base URL.", Default: DefaultBaseURL,
				Starts: []string{"https://", "http://"}, Env: []string{"BROWSERBASE_BASE_URL"}, Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: APIKeyEnv, Title: "Browserbase"}, {Name: ProjectIDEnv}},
		Shapes: []config.CredentialShape{{Pattern: `bb_live_[A-Za-z0-9_-]{10,}`}}})
}
