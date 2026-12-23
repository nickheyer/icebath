package wire

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Limits on how much of an error answer is read and quoted.
const (
	errorBodyLimit = 4096
	excerptChars   = 200
	headerChars    = 120
)

// originHeaders are the response headers that name the hop that answered. proxyHeaders are the ones only an intermediary sets: the
// connector sets none of them, not even Server.
var (
	originHeaders = []string{"Server", "Via", "Proxy-Status", "X-Squid-Error"}
	proxyHeaders  = []string{"Via", "Proxy-Status", "X-Squid-Error"}
	// Server values of egress, CDN and mesh proxies that can answer on their own with a JSON error body.
	proxyServers = []string{"squid", "envoy", "cloudflare", "zscaler", "bluecoat", "proxysg", "netskope", "forcepoint"}
)

// HTTPError is a non-2xx answer on one of the connector's HTTP routes. An egress proxy between the link and the connector answers
// with its own status codes, so the error says who answered: the connector always refuses with a JSON {"error": reason} body and none
// of the proxy headers.
type HTTPError struct {
	Status int
	Header http.Header
	Body   []byte
	// Credentials sent with the request, scrubbed literally from anything quoted.
	secrets []string
}

// answered reads a non-2xx response into an HTTPError.
func answered(response *http.Response, secrets ...string) *HTTPError {
	body, _ := io.ReadAll(io.LimitReader(response.Body, errorBodyLimit))
	return &HTTPError{Status: response.StatusCode, Header: response.Header, Body: body, secrets: secrets}
}

// Error describes the answer with its status, the headers naming the hop that sent it, and a short redacted body excerpt.
func (e *HTTPError) Error() string {
	var parts []string
	for _, name := range originHeaders {
		if value := e.Header.Get(name); value != "" {
			// A hop can echo the bearer into a header, so the whole value is redacted before it is cut.
			parts = append(parts, strings.ToLower(name)+"="+cut(redacted(strings.Join(strings.Fields(value), " "), e.secrets...), headerChars))
		}
	}
	// Exact credentials are removed before the cut so a token straddling it cannot leave a prefix behind.
	if text := scrub(strings.Join(strings.Fields(strings.ToValidUTF8(string(e.Body), "�")), " "), e.secrets...); text != "" {
		excerpt := cut(text, excerptChars)
		if excerpt != text {
			excerpt += "..."
		}
		parts = append(parts, fmt.Sprintf("body=%q", redacted(excerpt, e.secrets...)))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d (%s)", e.Status, strings.Join(parts, " "))
}

// Reason returns the connector's own refusal reason, redacted, or "" when the body is not the connector's JSON error.
func (e *HTTPError) Reason() string {
	var parsed struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(e.Body, &parsed) != nil {
		return ""
	}
	reason, _ := parsed.Error.(string)
	return redacted(strings.TrimSpace(reason), e.secrets...)
}

// Proxied reports whether a response header names a hop other than the connector, so a JSON error body is that hop's, not a refusal
// from the connector.
func (e *HTTPError) Proxied() bool {
	for _, name := range proxyHeaders {
		if e.Header.Get(name) != "" {
			return true
		}
	}
	server := strings.ToLower(e.Header.Get("Server"))
	for _, name := range proxyServers {
		if strings.Contains(server, name) {
			return true
		}
	}
	return false
}

// Refused reports whether the connector itself refused with a reason that retrying soon will not change: a 4xx other than 408 or 429
// carrying its JSON reason and no proxy fingerprint.
func (e *HTTPError) Refused() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusRequestTimeout && e.Status != http.StatusTooManyRequests &&
		e.Reason() != "" && !e.Proxied()
}

// redacted removes each exact credential from text, then applies shape redaction.
func redacted(text string, secrets ...string) string {
	return redact.Shapes(scrub(text, secrets...), redact.Mode{Force: true, URLs: true})
}

// scrub replaces each non-empty credential in text.
func scrub(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "***")
		}
	}
	return text
}

// cut returns at most n runes of text.
func cut(text string, n int) string {
	if runes := []rune(text); len(runes) > n {
		return string(runes[:n])
	}
	return text
}
