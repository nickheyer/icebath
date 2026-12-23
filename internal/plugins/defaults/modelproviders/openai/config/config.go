package config

import (
	"cmp"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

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

// LoginFlow values for signing in to ChatGPT.
const (
	DeviceCode = "device_code"
	Browser    = "browser"
)

const RefreshTimeoutEnv = "ICEBATH_CODEX_REFRESH_TIMEOUT_SECONDS"

// Host is OpenAI's API host, which receives organization and project headers.
const Host = "api.openai.com"

// FastRegions lists data-residency regions where OpenAI offers fast service tiers ("priority" or "ultrafast").
var FastRegions = []string{"us", "eu"}

// Region returns the data-residency region prefix before .api.openai.com (case-insensitive, ignoring trailing dots).
// It returns false for api.openai.com and non-OpenAI hosts.
func Region(base string) (string, bool) {
	region, ok := strings.CutSuffix(httpx.BaseHost(base), "."+Host)
	if !ok {
		return "", false
	}
	return region, true
}

// Headers lists OpenAI API headers populated from environment variables and provider settings.
// These apply only to API-key requests, never to ChatGPT OAuth or Codex backend requests.
var Headers = []provider.HeaderSource{
	{Header: "OpenAI-Organization", Variable: OrganizationEnv, Setting: Organization, Hosts: []string{Host}, APIKeyOnly: true},
	{Header: "OpenAI-Project", Variable: ProjectEnv, Setting: Project, Hosts: []string{Host}, APIKeyOnly: true},
}

// IsAPIHost reports whether base points at OpenAI's API-key host (api.openai.com),
// which does not accept ChatGPT OAuth tokens.
func IsAPIHost(base string) bool {
	return httpx.BaseHostMatches(base, Host)
}

// codexOrigin is the origin of OpenAI's Codex backend.
var codexOrigin = httpx.Origin{Scheme: "https", Host: "chatgpt.com", Port: 443}

// IsCodexBackend reports whether base points directly at OpenAI's Codex backend (https://chatgpt.com:443/backend-api/codex...) rather than
// a proxy, following Python urlparse normalization rules.
func IsCodexBackend(base string) bool {
	text := strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(strings.TrimLeftFunc(base, func(r rune) bool { return r <= ' ' }))
	const scheme = "https://"
	if len(text) < len(scheme) || !strings.EqualFold(text[:len(scheme)], scheme) {
		return false
	}
	netloc, path := text[len(scheme):], ""
	if end := strings.IndexAny(netloc, "/?#"); end >= 0 {
		netloc, path = netloc[:end], netloc[end:]
	}
	host, _, _ := strings.Cut(netloc[strings.LastIndexByte(netloc, '@')+1:], ":")
	if !strings.EqualFold(host, codexOrigin.Host) || jsonx.PyStrip(netloc) != netloc || httpx.BaseOrigin(scheme+netloc) != codexOrigin {
		return false
	}
	path, _, _ = strings.Cut(path, "#")
	path, _, _ = strings.Cut(path, "?")
	if slash := strings.LastIndexByte(path, '/'); slash >= 0 {
		if semicolon := strings.IndexByte(path[slash:], ';'); semicolon >= 0 {
			path = path[:slash+semicolon]
		}
	}
	path = strings.TrimRight(path, "/")
	return path == "/backend-api/codex" || strings.HasPrefix(path, "/backend-api/codex/")
}

// CodexBase resolves a Codex backend base URL for an OpenAI OAuth route.
// ICEBATH_CODEX_BASE_URL always wins when set; api.openai.com and empty values fall back to CodexBaseURL.
func CodexBase(base string, getenv func(string) string) string {
	if getenv != nil {
		if override := strings.TrimRight(strings.TrimSpace(getenv(CodexBaseURLEnv)), "/"); override != "" {
			return override
		}
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" || IsAPIHost(base) {
		return CodexBaseURL
	}
	return base
}

// OAuthBaseURL resolves the inference base URL for an OpenAI ChatGPT OAuth account.
// It always prefers ICEBATH_CODEX_BASE_URL when set. Otherwise it defaults to CodexBaseURL,
// honoring a provider-configured base_url only when explicitly configured in settings (not
// inherited from OPENAI_BASE_URL) and not pointing at api.openai.com.
func OAuthBaseURL(base string, address provider.Written, settings config.View, getenv func(string) string) (resolved string, custom bool) {
	if getenv == nil && settings.Config() != nil {
		getenv = settings.Getenv
	}
	if getenv != nil {
		if override := strings.TrimRight(strings.TrimSpace(getenv(CodexBaseURLEnv)), "/"); override != "" {
			return override, false
		}
	}
	candidate := strings.TrimRight(strings.TrimSpace(cmp.Or(address.Read, base)), "/")
	if address.Set && candidate != "" && !IsAPIHost(candidate) {
		fromEnv := strings.Contains(address.As, "${"+BaseURLEnv+"}")
		if !fromEnv {
			if settings.Config() != nil {
				stored, _ := settings.Stored(providerconfig.BaseURL).(string)
				fromEnv = strings.TrimSpace(stored) == ""
			} else if getenv != nil {
				envBase := strings.TrimRight(strings.TrimSpace(getenv(BaseURLEnv)), "/")
				fromEnv = envBase != "" && candidate == envBase
			}
		}
		if !fromEnv {
			return candidate, true
		}
	}
	return CodexBaseURL, false
}
