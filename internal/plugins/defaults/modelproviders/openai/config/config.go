package config

import "github.com/nickheyer/icebath/v2/internal/provider"

const (
	Name         = "openai"
	Title        = "OpenAI"
	BaseURL      = "https://api.openai.com/v1"
	CodexBaseURL = "https://chatgpt.com/backend-api/codex"
)

const (
	APIKeyEnv       = "OPENAI_API_KEY"
	BaseURLEnv      = "OPENAI_BASE_URL"
	CodexBaseURLEnv = "ICEBATH_CODEX_BASE_URL"
	OrganizationEnv = "OPENAI_ORG_ID"
	ProjectEnv      = "OPENAI_PROJECT_ID"
)

// Account fields below the account name.
const (
	AccessToken  = "access_token"
	RefreshToken = "refresh_token"
	LastRefresh  = "last_refresh"
)

// Provider settings below providers.<name>.
const (
	Organization   = "organization"
	Project        = "project"
	LoginFlow      = "login_flow"
	RefreshTimeout = "refresh_timeout"
	Daybreak       = "daybreak"
	LargerWindow   = "larger_window"
)

// Ways of signing in to ChatGPT.
const (
	DeviceCode = "device_code"
	Browser    = "browser"
)

const RefreshTimeoutEnv = "ICEBATH_CODEX_REFRESH_TIMEOUT_SECONDS"

// Host of OpenAI's own API, the one host the variables' organization and project go to.
const Host = "api.openai.com"

// Headers OpenAI's API takes from environment variables and provider settings.
var Headers = []provider.HeaderSource{
	{Header: "OpenAI-Organization", Variable: OrganizationEnv, Setting: Organization, Hosts: []string{Host}},
	{Header: "OpenAI-Project", Variable: ProjectEnv, Setting: Project, Hosts: []string{Host}},
}
