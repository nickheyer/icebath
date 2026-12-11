package config

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Hosts of Google's native Gemini API: Vertex AI, and AI Studio, which also accepts Google Cloud tokens.
const (
	Host       = "aiplatform.googleapis.com"
	StudioHost = "generativelanguage.googleapis.com"
)

// Native reports whether address points to Google's native Gemini API on Vertex AI or AI Studio rather than an OpenAI-compatible endpoint.
func Native(address string) bool {
	return Own(address) || Studio(address)
}

// Own reports whether address points to the native Gemini API of Vertex AI rather than one of its OpenAI-compatible endpoints.
func Own(address string) bool {
	normalized, ok := native(address)
	return ok && strings.Contains(normalized, Host) && !strings.Contains(normalized, "/endpoints/")
}

// Studio reports whether address points to AI Studio's native Gemini API, which also takes Google Cloud tokens, rather than its
// OpenAI-compatible endpoint.
func Studio(address string) bool {
	normalized, ok := native(address)
	return ok && strings.Contains(normalized, StudioHost)
}

// native returns address trimmed and lowercased like Python's str.lower, and whether it can be a native address at all: an
// OpenAI-compatible endpoint ends in /openai.
func native(address string) (string, bool) {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimRight(jsonx.PyStrip(address), "/"), "\u0130", "i\u0307"))
	return normalized, !strings.HasSuffix(normalized, "/openai")
}

// Hosted reports whether address names the Vertex AI host anywhere in it, ignoring ASCII case.
func Hosted(address string) bool {
	return strings.Contains(asciiLower(address), Host)
}

// versionSegment matches an API version path segment such as v1 or v1beta1.
var versionSegment = regexp.MustCompile(`(?i)^v\p{Nd}+(?:alpha|beta)?\p{Nd}*$`)

// openaiSuffix matches the /openai suffix of the OpenAI-compatible endpoint, including the Turkish dotted and dotless i.
var openaiSuffix = regexp.MustCompile(`(?i)/opena[i\x{130}\x{131}]\z`)

// Base rewrites a Vertex AI address into its native generateContent base: an endpoint path becomes publishers/google, /openai is
// stripped, and v1beta1 is added when the address names neither a project nor an API version.
func Base(address string) string {
	trimmed := strings.TrimRight(jsonx.PyStrip(address), "/")
	if i := strings.Index(asciiLower(trimmed), "/endpoints/"); i >= 0 {
		trimmed = trimmed[:i] + "/publishers/google"
	}
	trimmed = strings.TrimRight(openaiSuffix.ReplaceAllString(trimmed, ""), "/")
	lower, versioned := asciiLower(trimmed), versionSegment.MatchString(trimmed[strings.LastIndex(trimmed, "/")+1:])
	switch {
	case !strings.Contains(lower, Host) && versioned:
		// The host appeared only after the endpoint path, so what is left is a plain native base.
		return trimmed
	case !strings.Contains(lower, Host):
		return trimmed + "/v1beta"
	case strings.HasSuffix(lower, "/publishers/google"):
		return trimmed
	}
	if !strings.Contains(lower, "/projects/") && !versioned {
		trimmed += "/v1beta1"
	}
	return trimmed + "/publishers/google"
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
