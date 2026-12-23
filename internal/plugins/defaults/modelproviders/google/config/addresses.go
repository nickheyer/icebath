package config

import (
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Hosts served by Google's AI APIs.
const (
	StudioHost      = "generativelanguage.googleapis.com"
	VertexHost      = "aiplatform.googleapis.com"
	CodeAssistHost  = "cloudcode-pa.googleapis.com"
	AntigravityHost = "daily-cloudcode-pa.googleapis.com"
)

// Native reports whether address points to Google's native API (AI Studio or Vertex AI) rather than an OpenAI-compatible address.
func Native(address string) bool {
	return Studio(address) || VertexOwn(address)
}

// Studio reports whether address points to AI Studio's native API rather than its OpenAI-compatible address.
func Studio(address string) bool {
	normalized, ok := native(address)
	return ok && strings.Contains(normalized, StudioHost)
}

// VertexOwn reports whether address points to Vertex AI's native API rather than one of its OpenAI-compatible addresses.
func VertexOwn(address string) bool {
	normalized, ok := native(address)
	return ok && (strings.Contains(normalized, VertexHost) || VertexDomain(address)) && !strings.Contains(normalized, "/endpoints/")
}

// VertexHosted reports whether address contains the Vertex AI host anywhere in it, ignoring ASCII case, or its host is a Vertex AI host.
func VertexHosted(address string) bool {
	return strings.Contains(asciiLower(address), VertexHost) || VertexDomain(address)
}

// VertexDomain reports whether the host of address is a Vertex AI API host: the global host, a regional host such as
// us-central1-aiplatform.googleapis.com, or a multi-region host such as aiplatform.us.rep.googleapis.com. It reads the host alone, so an
// address that names a Vertex AI host only in its path or under another domain is not one.
func VertexDomain(address string) bool {
	vertex, domain, _ := strings.Cut(VertexHost, ".")
	rest, ok := strings.CutSuffix(httpx.BaseHost(address), "."+domain)
	label, _, _ := strings.Cut(rest, ".")
	return ok && (label == vertex || strings.HasSuffix(label, "-"+vertex))
}

// IsAntigravityHost reports whether address targets the Antigravity Code Assist host.
func IsAntigravityHost(address string) bool {
	return strings.Contains(asciiLower(address), AntigravityHost)
}

// native returns address trimmed and lowercased like Python's str.lower, and whether it can be a native address at all: the
// OpenAI-compatible address ends in /openai.
func native(address string) (string, bool) {
	normalized := pyLower(strings.TrimRight(jsonx.PyStrip(address), "/"))
	return normalized, !strings.HasSuffix(normalized, "/openai")
}

// versionSegment matches an API version path segment such as v1 or v1beta, compiled on first use.
var versionSegment = lazyRegexp(`(?i)^v\p{Nd}+(?:alpha|beta)?\p{Nd}*$`)

// openaiSuffix matches the /openai suffix of the OpenAI-compatible address, including the Turkish dotted and dotless i, compiled on
// first use.
var openaiSuffix = lazyRegexp(`(?i)/opena[i\x{130}\x{131}]\z`)

// Base normalizes a Google AI Studio or Vertex AI Express base URL to its native address: it strips /openai, turns a Vertex path into
// publishers/google, and adds an API version when the address omits one. An empty address gives the AI Studio base.
func Base(base string) string {
	trimmed := strings.TrimRight(jsonx.PyStrip(base), "/")
	if lower := asciiLower(trimmed); VertexHosted(trimmed) {
		if i := strings.Index(lower, "/endpoints/"); i >= 0 {
			trimmed = trimmed[:i] + "/publishers/google"
		}
	}
	trimmed = strings.TrimRight(openaiSuffix().ReplaceAllString(trimmed, ""), "/")
	if trimmed == "" {
		trimmed = BaseURL
	}
	last := trimmed[strings.LastIndex(trimmed, "/")+1:]
	lower := asciiLower(trimmed)
	if VertexHosted(trimmed) {
		if strings.HasSuffix(lower, "/publishers/google") {
			return trimmed
		}
		if !strings.Contains(lower, "/projects/") && !versionSegment().MatchString(last) {
			trimmed += "/v1beta1"
		}
		return trimmed + "/publishers/google"
	}
	if versionSegment().MatchString(last) {
		return trimmed
	}
	return trimmed + "/v1beta"
}

// VertexBase rewrites a Vertex AI address into its native generateContent base: an /endpoints/ path becomes publishers/google, /openai is
// stripped, and v1beta1 is added when the address omits both a project and an API version.
func VertexBase(address string) string {
	trimmed := strings.TrimRight(jsonx.PyStrip(address), "/")
	if i := strings.Index(asciiLower(trimmed), "/endpoints/"); i >= 0 {
		trimmed = trimmed[:i] + "/publishers/google"
	}
	trimmed = strings.TrimRight(openaiSuffix().ReplaceAllString(trimmed, ""), "/")
	lower, versioned := asciiLower(trimmed), versionSegment().MatchString(trimmed[strings.LastIndex(trimmed, "/")+1:])
	vertex := VertexHosted(trimmed)
	switch {
	case !vertex && versioned:
		// The host appeared only after the /endpoints/ path, so what is left is a plain native base.
		return trimmed
	case !vertex:
		return trimmed + "/v1beta"
	case strings.HasSuffix(lower, "/publishers/google"):
		return trimmed
	}
	if !strings.Contains(lower, "/projects/") && !versioned {
		trimmed += "/v1beta1"
	}
	return trimmed + "/publishers/google"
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
