package provider

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// hostModes maps hosts that require a single request format to that APIMode.
var hostModes = map[string]APIMode{"api.x.ai": ModeCodexResponses, "api.meta.ai": ModeCodexResponses, "api.actual.inc": ModeChatCompletions,
	"api.router.com": ModeCodexResponses, "api.anthropic.com": ModeAnthropicMessages}

// ModeForURL returns the required APIMode for address based on hostModes, OpenAI API hosts, Anthropic path suffixes (/anthropic,
// /anthropic/v1), the api.kimi.com coding endpoint, or native Gemini URLs. Returns empty if no specific mode is required.
func ModeForURL(address string) APIMode {
	host := httpx.BaseHost(address)
	if mode, ok := hostModes[host]; ok {
		return mode
	}
	if httpx.BaseHostMatches(address, "api.openai.com") {
		return ModeCodexResponses
	}
	normalized := strings.TrimRight(pyLower(jsonx.PyStrip(address)), "/")
	path := httpx.BasePath(normalized)
	if strings.HasSuffix(path, "/anthropic") || strings.HasSuffix(path, "/anthropic/v1") || host == "api.kimi.com" && strings.Contains(normalized, "/coding") {
		return ModeAnthropicMessages
	}
	if NativeGemini(address) {
		return ModeGeminiNative
	}
	return ""
}

// NativeGemini reports whether address points to Google's native Gemini API (AI Studio or Vertex AI express) rather than the
// OpenAI-compatible endpoint.
func NativeGemini(address string) bool {
	normalized := pyLower(strings.TrimRight(jsonx.PyStrip(address), "/"))
	if strings.HasSuffix(normalized, "/openai") {
		return false
	}
	return strings.Contains(normalized, "generativelanguage.googleapis.com") ||
		strings.Contains(normalized, "aiplatform.googleapis.com") && !strings.Contains(normalized, "/endpoints/")
}

// pyLower lowercases text matching Python's str.lower for this file's checks, mapping U+0130 (İ) to 'i' + U+0307.
func pyLower(text string) string {
	return strings.ToLower(strings.ReplaceAll(text, "İ", "i̇"))
}

// asciiLower lowercases ASCII letters only so byte indices remain unchanged.
func asciiLower(text string) string {
	out := []byte(text)
	for i, c := range out {
		if 'A' <= c && c <= 'Z' {
			out[i] = c + 'a' - 'A'
		}
	}
	return string(out)
}

// versionSegment matches an API version path segment such as v1 or v1beta.
var versionSegment = regexp.MustCompile(`(?i)^v\p{Nd}+(?:alpha|beta)?\p{Nd}*$`)

// openaiSuffix matches the /openai suffix (including Turkish dotted/dotless I variants) on a Gemini URL.
var openaiSuffix = regexp.MustCompile(`(?i)/opena[iİı]\z`)

// GeminiBase normalizes a Gemini base URL to its native endpoint, stripping /openai, converting Vertex endpoints to publishers/google, and
// adding an API version if missing.
func GeminiBase(base string) string {
	trimmed := strings.TrimRight(jsonx.PyStrip(base), "/")
	if lower := asciiLower(trimmed); strings.Contains(lower, "aiplatform.googleapis.com") {
		if i := strings.Index(lower, "/endpoints/"); i >= 0 {
			trimmed = trimmed[:i] + "/publishers/google"
		}
	}
	trimmed = strings.TrimRight(openaiSuffix.ReplaceAllString(trimmed, ""), "/")
	if trimmed == "" {
		trimmed = "https://generativelanguage.googleapis.com/v1beta"
	}
	last := trimmed[strings.LastIndex(trimmed, "/")+1:]
	lower := asciiLower(trimmed)
	if strings.Contains(lower, "aiplatform.googleapis.com") {
		if strings.HasSuffix(lower, "/publishers/google") {
			return trimmed
		}
		if !strings.Contains(lower, "/projects/") && !versionSegment.MatchString(last) {
			trimmed += "/v1beta1"
		}
		return trimmed + "/publishers/google"
	}
	if versionSegment.MatchString(last) {
		return trimmed
	}
	return trimmed + "/v1beta"
}

// assistVersion matches a Code Assist API version segment such as v1internal or v1alpha.
var assistVersion = regexp.MustCompile(`(?i)^v\d+(?:alpha|beta|internal)?\d*$`)

// AssistBase normalizes a Google Code Assist base URL, appending /v1internal if no version segment is present.
func AssistBase(base string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if trimmed == "" {
		trimmed = "https://cloudcode-pa.googleapis.com"
	}
	if assistVersion.MatchString(trimmed[strings.LastIndex(trimmed, "/")+1:]) {
		return trimmed
	}
	return trimmed + "/v1internal"
}

// KnownMode reports whether mode is a supported API mode setting value.
func KnownMode(mode string) bool {
	switch APIMode(mode) {
	case ModeChatCompletions, ModeAnthropicMessages, ModeCodexResponses, ModeGeminiNative, ModeBedrockConverse, ModeCodexAppServer:
		return true
	}
	return false
}

// codexOrigin is the canonical origin for OpenAI's Codex backend.
var codexOrigin = httpx.Origin{Scheme: "https", Host: "chatgpt.com", Port: 443}

// OfficialCodex reports whether base points directly to OpenAI's Codex backend (https://chatgpt.com:443/backend-api/codex...) rather than a
// proxy, matching Python urlparse normalization rules.
func OfficialCodex(base string) bool {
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
