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

// maxBody caps the bytes that Send reads from an answer
const maxBody = 64 << 20

// Request is one call to a web backend
type Request struct {
	// Method is GET when empty
	Method string
	URL    string
	Query  url.Values
	Header map[string]string
	// Body is sent in JSON form when it is not nil
	Body any
	// Timeout limits how long the call may take. A zero Timeout leaves the call unlimited
	Timeout time.Duration
	// Base is the start of the URL that a setting gives, and Shown is that start in the written form of the setting, with every ${NAME}
	// kept. A call error shows Shown in place of Base, so no error reveals the value of a variable. Both are empty when no setting gives
	// the URL
	Base, Shown string
}

// Address returns the backend address that the setting under the key gives, without a trailing slash, or the fallback when the setting is
// empty. used is the expanded value for requests, and shown is the written value with every ${NAME} kept, which errors and messages show
// in its place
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
	// Address that answered, after redirects
	URL string
}

// Send sends the request with the proxy and the authorities that the profile environment sets, and reads the full answer. It sends
// through a Configured client, so it follows up to 10 redirects, Redirected keeps the request credentials and body on their own origin,
// and a redirect to another origin passes the Client checks for private addresses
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

// Configured returns the client for calls to an address that a setting gives. The user chose that address, so the first request goes
// through the transport even when the address is in a private network. The client follows up to 10 redirects under Redirected, which
// keeps the request credentials and body on the first address's origin. A redirect on that origin goes through the transport like the
// first request. The server chose the redirect target on another origin, so that hop passes the Client checks. Unless the web
// settings allow private addresses, SafeURL refuses a target in a private or internal network, and the connection refuses each such
// address it would dial
func Configured(cfg *config.Config, transport *http.Transport) *http.Client {
	checked := Client(cfg, 0, true)
	away := checked.Transport.(*http.Transport)
	// A hop to another origin keeps the transport's waits, and its connection closes after the hop, so no idle connection outlives the
	// call
	away.TLSHandshakeTimeout, away.ResponseHeaderTimeout, away.DisableKeepAlives = transport.TLSHandshakeTimeout,
		transport.ResponseHeaderTimeout, true
	return &http.Client{Transport: &guarded{home: transport, away: away}, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if httpx.SameBaseOrigin(via[0].URL.String(), next.URL.String()) {
			return Redirected(next, via)
		}
		return checked.CheckRedirect(next, via)
	}}
}

// guarded sends each request that a Configured client makes. The first request and every redirect on its origin go through home, and
// every redirect to another origin goes through away, the Client transport, which checks each address before it connects
type guarded struct {
	home, away http.RoundTripper
}

// RoundTrip finds the first request in the redirect chain through each Response, then sends the request through home or away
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

// Text returns the answer in text form, decoded from the charset in its Content-Type, or read in UTF-8 when the charset is missing or
// unknown
func (r *Response) Text() string {
	return strings.ToValidUTF8(string(Decoded(r.Header.Get("Content-Type"), r.Body)), "�")
}

// Decode reads the JSON answer into v, decoded from the charset in its Content-Type
func (r *Response) Decode(v any) error {
	return json.Unmarshal(Decoded(r.Header.Get("Content-Type"), r.Body), v)
}

// Detail returns the text of a failed answer, or its HTTP status when the answer text is empty
func (r *Response) Detail() string {
	if text := strings.TrimSpace(r.Text()); text != "" {
		return text
	}
	return fmt.Sprintf("HTTP %d", r.Status)
}

// Decoded converts the body to UTF-8 from the charset that the content type gives. It returns the body unchanged when that charset is
// UTF-8, when the content type has no charset parameter, and when no decoder knows the charset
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

// Origin reports whether a page error is the HTTP answer from the page itself, which every backend reads the same way
func Origin(message string) bool {
	return originError.MatchString(message)
}

// HTTP status a vendor gives for a page: a three digit code as a number, or as decimal text in any script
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

// Decimal digits of any script as ASCII digits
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

// Error naming the page's own HTTP answer when the status is 400 or above, the reason after it. Empty for any other status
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

// WithStatus marks the page as failed when its own answer was 400 or above, and keeps its body as content
func (p *Page) WithStatus(status any, reason string) *Page {
	if failure := OriginError(status, reason); failure != "" {
		p.Error = failure
	}
	return p
}

// Refused returns the page for a URL that a vendor listed as failed. The page error is the page's own answer when the vendor gives a
// usable status, and otherwise what the vendor said
func Refused(url string, status any, reason, body string) *Page {
	if failure := OriginError(status, ""); failure != "" {
		return &Page{URL: url, Error: failure, Content: body, Source: url}
	}
	return &Page{URL: url, Error: cmp.Or(body, reason, "extraction failed"), Source: url}
}

// GetJSON sends a GET with Send and reads the JSON answer into v. It returns nil on success, and otherwise the failed search to give
// back: the backend could not be reached, answered with a status other than 2xx, or answered without JSON. The failure for an unreached
// backend uses reach for its name, or the label when reach is empty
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

// Text is a JSON value read in text form. A string stays unchanged, a number or boolean keeps its written form, null becomes an empty
// string, and an array or object keeps its JSON text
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
