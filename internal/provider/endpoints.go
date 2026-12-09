package provider

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// hostModes maps each host that takes only one request format to that format
var hostModes = map[string]APIMode{"api.x.ai": ModeCodexResponses, "api.meta.ai": ModeCodexResponses, "api.actual.inc": ModeChatCompletions,
	"api.router.com": ModeCodexResponses, "api.anthropic.com": ModeAnthropicMessages}

// ModeForURL returns the request format that an endpoint address requires: the format for its host in hostModes, the Responses API for
// OpenAI's own API hosts (api.openai.com and its subdomains, such as us.api.openai.com), Anthropic messages for a path that ends in
// /anthropic or /anthropic/v1 or for the coding plan endpoint at api.kimi.com, and the native Gemini API for Google's own Gemini addresses.
// It returns an empty mode when the address says nothing about a format. The host and the path come from httpx.BaseHost and
// httpx.BasePath, so a bare host such as api.openai.com/v1 counts, and a lookalike host or a host name in the path never matches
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

// NativeGemini reports whether the address is Google's own Gemini API in AI Studio or Vertex AI express mode, and not the OpenAI-compatible
// Gemini API
func NativeGemini(address string) bool {
	normalized := pyLower(strings.TrimRight(jsonx.PyStrip(address), "/"))
	if strings.HasSuffix(normalized, "/openai") {
		return false
	}
	return strings.Contains(normalized, "generativelanguage.googleapis.com") ||
		strings.Contains(normalized, "aiplatform.googleapis.com") && !strings.Contains(normalized, "/endpoints/")
}

// pyLower lowercases text the way Python's str.lower does for the checks in this file: the Go mapping, except that the capital I with a dot
// above (U+0130) becomes an i and a combining dot above (U+0307) like the Python mapping. The final sigma, the other letter that the two
// mappings treat differently, never decides a check in this file
func pyLower(text string) string {
	return strings.ToLower(strings.ReplaceAll(text, "İ", "i̇"))
}

// asciiLower lowercases only the ASCII letters in text, so every byte index in the result is the same index in the text. For the ASCII
// words that this file compares, the result matches where the Python lowercase form matches: only the Kelvin sign and the capital I with a
// dot above lower to ASCII letters in Python, and no word here has a k or a containment test that could end on that i
func asciiLower(text string) string {
	out := []byte(text)
	for i, c := range out {
		if 'A' <= c && c <= 'Z' {
			out[i] = c + 'a' - 'A'
		}
	}
	return string(out)
}

// versionSegment matches an API version segment such as v1 or v1beta, with any Unicode decimal digit like the Python pattern
var versionSegment = regexp.MustCompile(`(?i)^v\p{Nd}+(?:alpha|beta)?\p{Nd}*$`)

// openaiSuffix matches the OpenAI-compatible suffix on a Gemini address in any case. The i also matches the dotted capital I and the
// dotless i, the two letters that the Python pattern matches in any case beyond I
var openaiSuffix = regexp.MustCompile(`(?i)/opena[iİı]\z`)

// GeminiBase returns the native base for a Gemini address: the OpenAI suffix comes off, a Vertex OpenAI endpoint becomes its
// publishers/google path, an express base is completed to that path, and the API version is added when the address has no version
// segment. An empty address gives the AI Studio v1beta base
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

// assistVersion matches the version segment in a Code Assist address, such as v1internal or v1alpha
var assistVersion = regexp.MustCompile(`(?i)^v\d+(?:alpha|beta|internal)?\d*$`)

// AssistBase returns the base for Google's Code Assist API at an address: the address with its API version, or with v1internal when the
// address has no version segment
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

// KnownMode reports whether the mode is a request format that a setting accepts
func KnownMode(mode string) bool {
	switch APIMode(mode) {
	case ModeChatCompletions, ModeAnthropicMessages, ModeCodexResponses, ModeGeminiNative, ModeBedrockConverse, ModeCodexAppServer:
		return true
	}
	return false
}

// codexOrigin is the origin for OpenAI's own Codex backend
var codexOrigin = httpx.Origin{Scheme: "https", Host: "chatgpt.com", Port: 443}

// OfficialCodex reports whether the address is OpenAI's own Codex backend and not a proxy for it: https at the host chatgpt.com on port
// 443, with the path /backend-api/codex or a path below it. It reads the address like Python's urlparse: leading controls and spaces and
// every tab, CR and LF are dropped, a trailing dot or a trailing space on the host makes another host, a port must be ASCII digits, and
// the path keeps its case and its percent escapes and loses its parameters and trailing slashes. httpx.BaseOrigin checks the brackets,
// the port and the Unicode form for the network location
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
