package config

import browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"

const (
	Key                = browserconfig.Key + ".camofox"
	URL                = Key + ".url"
	APIKey             = Key + ".api_key"
	UserID             = Key + ".user_id"
	SessionKey         = Key + ".session_key"
	AdoptExistingTab   = Key + ".adopt_existing_tab"
	ManagedPersistence = Key + ".managed_persistence"
	RewriteLoopback    = Key + ".rewrite_loopback_urls"
	LoopbackHostAlias  = Key + ".loopback_host_alias"
	CookiesDir         = Key + ".cookies_dir"
)

// Environment variable names matching Camofox server configuration.
const (
	URLEnv               = "CAMOFOX_URL"
	APIKeyEnv            = "CAMOFOX_API_KEY"
	UserIDEnv            = "CAMOFOX_USER_ID"
	SessionKeyEnv        = "CAMOFOX_SESSION_KEY"
	AdoptExistingTabEnv  = "CAMOFOX_ADOPT_EXISTING_TAB"
	RewriteLoopbackEnv   = "CAMOFOX_REWRITE_LOOPBACK_URLS"
	LoopbackHostAliasEnv = "CAMOFOX_LOOPBACK_HOST_ALIAS"
)

// DefaultURL is the default Camofox server address.
const DefaultURL = "http://localhost:9377"

// Toolset is the Camofox toolset name and Task is the auxiliary browser_vision task key.
const (
	Toolset = "camofox"
	Task    = "camofox_vision"
)
