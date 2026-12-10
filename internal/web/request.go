package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cast"
	"golang.org/x/net/html/charset"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// maxBody caps the response body size read by Send.
const maxBody = 64 << 20

// Request describes an HTTP call to a web backend.
type Request struct {
	// HTTP method (defaults to GET)
	Method string
	URL    string
	Query  url.Values
	Header map[string]string
	// Optional JSON-serialized request body
	Body any
	// Request timeout (zero disables the timeout)
	Timeout time.Duration
	// Base is the resolved config base URL, and Shown is the unexpanded config value used to redact variables in errors.
	Base, Shown string
}

// Address reads a URL setting without a trailing slash (or fallback if empty),
// returning both the expanded URL and unexpanded display string.
func Address(cfg *config.Config, key, fallback string) (used, shown string) {
	used = strings.TrimRight(strings.TrimSpace(cfg.GetString(key)), "/")
	if used == "" {
		return fallback, fallback
	}
	return used, strings.TrimRight(strings.TrimSpace(cast.ToString(cfg.Written(key))), "/")
}

type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// Final URL after redirects
	URL string
}

// Send executes request using a Configured client (max 10 redirects, origin-scoped credentials/body, and cross-origin SSRF checks).
func Send(ctx context.Context, cfg *config.Config, request Request) (*Response, error) {
	var body io.Reader
	if request.Body != nil {
		data, err := json.Marshal(request.Body)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	if request.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, request.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, cmp.Or(request.Method, http.MethodGet), request.URL, body)
	if err != nil {
		return nil, httpx.Said(err, request.Base, request.Shown)
	}
	if len(request.Query) > 0 {
		query := req.URL.Query()
		for name, values := range request.Query {
			query[name] = values
		}
		req.URL.RawQuery = query.Encode()
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", provider.UserAgent("icebath"))
	if request.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range request.Header {
		req.Header.Set(name, value)
	}
	resp, err := Configured(cfg, httpx.Transport(cfg.Getenv)).Do(req)
	if err != nil {
		return nil, httpx.Said(err, request.Base, request.Shown)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, httpx.Said(err, request.Base, request.Shown)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: data, URL: resp.Request.URL.String()}, nil
}

// Configured returns an HTTP client for user-configured base URLs. Requests on the initial origin bypass private-IP blocks,
// while cross-origin redirects undergo SafeURL and dial-time SSRF checks.
func Configured(cfg *config.Config, transport *http.Transport) *http.Client {
	checked := Client(cfg, 0, true)
	away := checked.Transport.(*http.Transport)
	// Preserve transport timeouts on cross-origin hops and disable keep-alives.
	away.TLSHandshakeTimeout, away.ResponseHeaderTimeout, away.DisableKeepAlives = transport.TLSHandshakeTimeout,
		transport.ResponseHeaderTimeout, true
	return &http.Client{Transport: &guarded{home: transport, away: away}, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if httpx.SameBaseOrigin(via[0].URL.String(), next.URL.String()) {
			return Redirected(next, via)
		}
		return checked.CheckRedirect(next, via)
	}}
}

// guarded routes initial-origin requests through home and cross-origin redirects through away.
type guarded struct {
	home, away http.RoundTripper
}

// RoundTrip inspects the redirect chain's root request and selects home or away.
func (g *guarded) RoundTrip(req *http.Request) (*http.Response, error) {
	first := req
	for first.Response != nil && first.Response.Request != nil {
		first = first.Response.Request
	}
	if first == req || httpx.SameBaseOrigin(first.URL.String(), req.URL.String()) {
		return g.home.RoundTrip(req)
	}
	return g.away.RoundTrip(req)
}

func (r *Response) OK() bool {
	return r.Status >= 200 && r.Status < 300
}

// Text decodes the response body according to the Content-Type charset, defaulting to UTF-8.
func (r *Response) Text() string {
	return strings.ToValidUTF8(string(Decoded(r.Header.Get("Content-Type"), r.Body)), "�")
}

// Decode unmarshals the charset-decoded JSON response body into v.
func (r *Response) Decode(v any) error {
	return json.Unmarshal(Decoded(r.Header.Get("Content-Type"), r.Body), v)
}

// Detail returns the trimmed response text, or an HTTP status string if empty.
func (r *Response) Detail() string {
	if text := strings.TrimSpace(r.Text()); text != "" {
		return text
	}
	return fmt.Sprintf("HTTP %d", r.Status)
}

// Decoded converts body to UTF-8 using the Content-Type charset, returning body unchanged for UTF-8 or unknown charsets.
func Decoded(contentType string, body []byte) []byte {
	_, params, err := mime.ParseMediaType(contentType)
	label := strings.ToLower(params["charset"])
	if err != nil || label == "" || label == "utf-8" || label == "utf8" {
		return body
	}
	reader, err := charset.NewReaderLabel(label, bytes.NewReader(body))
	if err != nil {
		return body
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return body
	}
	return decoded
}

var originError = regexp.MustCompile(`^HTTP \d{3} from origin(?::|$)`)

// Origin reports whether message is a normalized origin HTTP status error.
func Origin(message string) bool {
	return originError.MatchString(message)
}

// Status parses a 3-digit HTTP status code from a number or numeric string.
func Status(value any) (int, bool) {
	var code int
	switch v := value.(type) {
	case float64:
		if v != float64(int(v)) {
			return 0, false
		}
		code = int(v)
	case int:
		code = v
	case json.Number:
		n, err := strconv.Atoi(v.String())
		if err != nil {
			return 0, false
		}
		code = n
	case string:
		n, err := strconv.Atoi(asciiDigits(strings.TrimSpace(v)))
		if err != nil {
			return 0, false
		}
		code = n
	default:
		return 0, false
	}
	if code < 100 || code > 999 {
		return 0, false
	}
	return code, true
}

// asciiDigits converts Unicode decimal digits to ASCII digits.
func asciiDigits(text string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x80 || !unicode.IsDigit(r) {
			return r
		}
		for _, span := range unicode.Nd.R16 {
			if uint16(r) >= span.Lo && uint16(r) <= span.Hi && r <= 0xFFFF {
				return '0' + (r-rune(span.Lo))%10
			}
		}
		for _, span := range unicode.Nd.R32 {
			if uint32(r) >= span.Lo && uint32(r) <= span.Hi {
				return '0' + (r-rune(span.Lo))%10
			}
		}
		return r
	}, text)
}

// OriginError formats an "HTTP <code> from origin" message for status >= 400.
func OriginError(status any, reason string) string {
	code, ok := Status(status)
	if !ok || code < 400 {
		return ""
	}
	text := "HTTP " + strconv.Itoa(code) + " from origin"
	if reason = strings.TrimSpace(reason); reason != "" {
		return text + ": " + reason
	}
	return text
}

// WithStatus sets Page.Error when status is 400 or higher, preserving Page.Content.
func (p *Page) WithStatus(status any, reason string) *Page {
	if failure := OriginError(status, reason); failure != "" {
		p.Error = failure
	}
	return p
}

// Refused builds a failed Page using OriginError if status is valid, or the vendor's error text otherwise.
func Refused(url string, status any, reason, body string) *Page {
	if failure := OriginError(status, ""); failure != "" {
		return &Page{URL: url, Error: failure, Content: body, Source: url}
	}
	return &Page{URL: url, Error: cmp.Or(body, reason, "extraction failed"), Source: url}
}

// GetJSON fetches a JSON endpoint via Send and decodes it into v, returning a failed *Results on transport, HTTP, or JSON errors.
func GetJSON(ctx context.Context, cfg *config.Config, label, reach string, request Request, v any) *Results {
	response, err := Send(ctx, cfg, request)
	if err != nil {
		return Failed(fmt.Sprintf("Could not reach %s: %v", cmp.Or(reach, label), err))
	}
	if !response.OK() {
		return Failed(fmt.Sprintf("%s returned HTTP %d", label, response.Status))
	}
	if response.Decode(v) != nil {
		return Failed(fmt.Sprintf("Could not parse %s response as JSON", label))
	}
	return nil
}

// Text unmarshals any JSON value as a string (scalars as written text, null as empty, arrays/objects as raw JSON).
type Text string

func (t *Text) UnmarshalJSON(data []byte) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch v := value.(type) {
	case nil:
		*t = ""
	case string:
		*t = Text(v)
	default:
		*t = Text(bytes.TrimSpace(data))
	}
	return nil
}

func (t Text) String() string { return string(t) }
