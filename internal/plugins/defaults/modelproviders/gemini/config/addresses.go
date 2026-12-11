package config

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Hosts of Google's native Gemini API: AI Studio, and Vertex AI, which also serves express-mode keys.
const (
	StudioHost = "generativelanguage.googleapis.com"
	VertexHost = "aiplatform.googleapis.com"
)

// Native reports whether address points to Google's native Gemini API (AI Studio or Vertex AI express) rather than its OpenAI-compatible
// endpoint.
func Native(address string) bool {
	return Studio(address) || Express(address)
}

// Studio reports whether address points to AI Studio's native Gemini API rather than its OpenAI-compatible endpoint.
func Studio(address string) bool {
	normalized, ok := native(address)
	return ok && strings.Contains(normalized, StudioHost)
}

// Express reports whether address points to the native Gemini API of Vertex AI, which also takes express-mode keys, rather than one of its
// OpenAI-compatible endpoints.
func Express(address string) bool {
	normalized, ok := native(address)
	return ok && strings.Contains(normalized, VertexHost) && !strings.Contains(normalized, "/endpoints/")
}

// native returns address trimmed and lowercased, and whether it can be a native address at all: the OpenAI-compatible endpoint ends in
// /openai.
func native(address string) (string, bool) {
	normalized := pyLower(strings.TrimRight(jsonx.PyStrip(address), "/"))
	return normalized, !strings.HasSuffix(normalized, "/openai")
}

// versionSegment matches an API version path segment such as v1 or v1beta.
var versionSegment = regexp.MustCompile(`(?i)^v\p{Nd}+(?:alpha|beta)?\p{Nd}*$`)

// openaiSuffix matches the /openai suffix of the OpenAI-compatible endpoint, including the Turkish dotted and dotless i.
var openaiSuffix = regexp.MustCompile(`(?i)/opena[i\x{130}\x{131}]\z`)

// Base normalizes a Gemini base URL to its native endpoint: it strips /openai, turns a Vertex endpoint path into publishers/google, and adds
// an API version when the address names none. An empty address gives the AI Studio base.
func Base(base string) string {
	trimmed := strings.TrimRight(jsonx.PyStrip(base), "/")
	if lower := asciiLower(trimmed); strings.Contains(lower, VertexHost) {
		if i := strings.Index(lower, "/endpoints/"); i >= 0 {
			trimmed = trimmed[:i] + "/publishers/google"
		}
	}
	trimmed = strings.TrimRight(openaiSuffix.ReplaceAllString(trimmed, ""), "/")
	if trimmed == "" {
		trimmed = BaseURL
	}
	last := trimmed[strings.LastIndex(trimmed, "/")+1:]
	lower := asciiLower(trimmed)
	if strings.Contains(lower, VertexHost) {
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

// pyLower lowercases text like Python's str.lower, mapping the dotted capital I to i followed by a combining dot.
func pyLower(text string) string {
	return strings.ToLower(strings.ReplaceAll(text, "\u0130", "i\u0307"))
}

// asciiLower lowercases ASCII letters only, so byte offsets stay the same.
func asciiLower(text string) string {
	out := []byte(text)
	for i, c := range out {
		if 'A' <= c && c <= 'Z' {
			out[i] = c + 'a' - 'A'
		}
	}
	return string(out)
}
