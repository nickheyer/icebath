package provider

import (
	"net/url"
	"regexp"
	"strings"
)

// Hosts that take one request format only
var hostModes = map[string]APIMode{"api.x.ai": ModeCodexResponses, "api.meta.ai": ModeCodexResponses, "api.actual.inc": ModeChatCompletions,
	"api.router.com": ModeCodexResponses, "api.anthropic.com": ModeAnthropicMessages}

// Host of an address in lower case, empty when it has none
func Hostname(address string) string {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Hostname())
}

// Request format an endpoint's address says it takes: its host's own, the Responses API of OpenAI's, Anthropic messages for an anthropic
// path or the coding plan endpoint of api.kimi.com. Empty when the address says nothing
func ModeForURL(address string) APIMode {
	host := Hostname(address)
	if mode, ok := hostModes[host]; ok {
		return mode
	}
	if host == "api.openai.com" {
		return ModeCodexResponses
	}
	normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(address), "/"))
	path := ""
	if parsed, err := url.Parse(normalized); err == nil {
		path = parsed.Path
	}
	if strings.HasSuffix(path, "/anthropic") || strings.HasSuffix(path, "/anthropic/v1") || host == "api.kimi.com" && strings.Contains(normalized, "/coding") {
		return ModeAnthropicMessages
	}
	if NativeGemini(address) {
		return ModeGeminiNative
	}
	return ""
}

// Whether the address is Google's own Gemini API, AI Studio's or Vertex AI express mode, rather than an OpenAI compatible surface of it
func NativeGemini(address string) bool {
	normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(address), "/"))
	if strings.HasSuffix(normalized, "/openai") {
		return false
	}
	return strings.Contains(normalized, "generativelanguage.googleapis.com") ||
		strings.Contains(normalized, "aiplatform.googleapis.com") && !strings.Contains(normalized, "/endpoints/")
}

var versionSegment = regexp.MustCompile(`(?i)^v\d+(?:alpha|beta)?\d*$`)

// Native base of a Gemini address: the OpenAI suffix taken off, a Vertex OpenAI endpoint as its publishers/google path, an express base
// completed to it, the API version added when missing. AI Studio's v1beta for none
func GeminiBase(base string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if lower := strings.ToLower(trimmed); strings.Contains(lower, "aiplatform.googleapis.com") {
		if i := strings.Index(lower, "/endpoints/"); i >= 0 {
			trimmed = trimmed[:i] + "/publishers/google"
		}
	}
	if strings.HasSuffix(strings.ToLower(trimmed), "/openai") {
		trimmed = strings.TrimRight(trimmed[:len(trimmed)-len("/openai")], "/")
	}
	if trimmed == "" {
		trimmed = "https://generativelanguage.googleapis.com/v1beta"
	}
	last := trimmed[strings.LastIndex(trimmed, "/")+1:]
	lower := strings.ToLower(trimmed)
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

// Version segment of a Code Assist address, such as v1internal or v1alpha
var assistVersion = regexp.MustCompile(`(?i)^v\d+(?:alpha|beta|internal)?\d*$`)

// Base of Google's Code Assist API at an address: the address with its API version, v1internal when it names none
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

// Request formats a setting may name
func KnownMode(mode string) bool {
	switch APIMode(mode) {
	case ModeChatCompletions, ModeAnthropicMessages, ModeCodexResponses, ModeGeminiNative, ModeBedrockConverse, ModeCodexAppServer:
		return true
	}
	return false
}

// Whether the address is OpenAI's own Codex backend rather than a proxy of it
func OfficialCodex(base string) bool {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Hostname(), "chatgpt.com") || parsed.Port() != "" && parsed.Port() != "443" {
		return false
	}
	path := strings.TrimRight(parsed.Path, "/")
	return path == "/backend-api/codex" || strings.HasPrefix(path, "/backend-api/codex/")
}
