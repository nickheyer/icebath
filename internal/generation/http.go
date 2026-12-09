package generation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Agent is the user agent that every generation service receives
var Agent = provider.UserAgent("Icebath-Agent")

// Failure describes why a JSON request failed. Error is the text that the model reads
type Failure struct {
	// Kind is request, http, timeout, unreachable, connection or invalid_json
	Kind  string
	Error string
	// Type is the failure kind that the model reads, such as api_error
	Type string
	// Status and Message are the answer status and the service message for an http failure
	Status  int
	Message string
}

// Said returns the failure with every use of the address start used replaced by shown, the reference that a setting writes for that
// start, so a failure never shows the value of a variable. It returns the failure itself when used and shown are equal or either is empty
func (f *Failure) Said(used, shown string) *Failure {
	if f == nil || used == "" || shown == "" || used == shown {
		return f
	}
	said := *f
	said.Error, said.Message = strings.ReplaceAll(said.Error, used, shown), strings.ReplaceAll(said.Message, used, shown)
	return &said
}

// Message returns the error message in a failed JSON reply, otherwise the full body.
func Message(_ int, body []byte) string {
	var reply struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(body, &reply) == nil {
		if fields, ok := reply.Error.(map[string]any); ok {
			if message, ok := fields["message"]; ok {
				return fmt.Sprint(message)
			}
		}
	}
	return strings.ToValidUTF8(string(body), "�")
}

// Post sends the payload as JSON with the headers through the proxy and authorities in the profile environment, and returns the JSON
// reply or the failure. connect limits the connection setup, and read limits each wait for the service. message words a failed reply,
// and Message words it when message is nil. The client follows redirects with httpx.Redirect, so the headers never reach another origin
// and a redirect off the origin never posts the payload again. An unfollowed redirect is a failure
func Post(ctx context.Context, env httpx.Env, address string, headers map[string]string, payload any, connect, read time.Duration, label string,
	message func(status int, body []byte) string) (any, *Failure) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, &Failure{Kind: "request", Error: fmt.Sprintf("%s request failed: %v", label, err), Type: "api_error"}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return nil, &Failure{Kind: "request", Error: fmt.Sprintf("%s request failed: %v", label, err), Type: "api_error"}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", Agent)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	transport := httpx.Transport(env).Clone()
	transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: connect})
	transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout = read, read
	defer transport.CloseIdleConnections()
	response, err := (&http.Client{Transport: transport, CheckRedirect: httpx.Redirect}).Do(request)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) && (strings.Contains(u.Err.Error(), "unsupported protocol scheme") || strings.Contains(u.Err.Error(), "no Host in request URL")) {
			return nil, &Failure{Kind: "request", Error: fmt.Sprintf("%s request failed: %v", label, err), Type: "api_error"}
		}
		return nil, transportFailure(err, label, read)
	}
	defer response.Body.Close()
	raw, err := Idle(response.Body, read, cancel)
	if err != nil {
		return nil, &Failure{Kind: "connection", Error: fmt.Sprintf("%s connection error: %v", label, err), Type: "connection_error"}
	}
	if response.StatusCode >= 300 {
		if message == nil {
			message = Message
		}
		said := cmp.Or(moved(response), message(response.StatusCode, raw))
		return nil, &Failure{Kind: "http", Error: fmt.Sprintf("%s image generation failed (%d): %s", label, response.StatusCode, said), Type: "api_error",
			Status: response.StatusCode, Message: said}
	}
	var reply any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, &Failure{Kind: "invalid_json", Error: fmt.Sprintf("%s returned invalid JSON: %v", label, err), Type: "invalid_response", Message: err.Error()}
	}
	return reply, nil
}

// moved returns the sentence for a redirect answer that points to another origin, or an empty string for any other answer. The client
// follows every redirect that keeps the request on its origin or has no body, so this answer comes from a redirect that would post the
// body to another origin. The sentence shows the redirect address without its user info, query and fragment.
func moved(response *http.Response) string {
	if response.StatusCode < 300 || response.StatusCode > 399 || response.Request == nil {
		return ""
	}
	target, err := response.Location()
	if err != nil || httpx.SameBaseOrigin(response.Request.URL.String(), target.String()) {
		return ""
	}
	shown := url.URL{Scheme: target.Scheme, Host: target.Host, Path: target.Path}
	return fmt.Sprintf("the service redirected the request to %s on another origin, which never gets the request body or the credentials",
		shown.String())
}

// transportFailure returns the failure for a request without a reply: a limit that ran out, a host that cannot be reached, or a broken
// connection
func transportFailure(err error, label string, read time.Duration) *Failure {
	var u *url.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &u) && u.Timeout() {
		return &Failure{Kind: "timeout", Error: fmt.Sprintf("%s image generation timed out (%ds)", label, int(read.Seconds())), Type: "timeout"}
	}
	var dns *net.DNSError
	var op *net.OpError
	if errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial" {
		return &Failure{Kind: "unreachable", Error: fmt.Sprintf("%s connection error: %v", label, err), Type: "connection_error"}
	}
	return &Failure{Kind: "connection", Error: fmt.Sprintf("%s connection error: %v", label, err), Type: "connection_error"}
}

// Idle reads a reply body in full. The limit bounds each wait for more data, and cancel stops the request when a wait runs out
func Idle(r io.Reader, limit time.Duration, cancel context.CancelFunc) ([]byte, error) {
	if limit <= 0 {
		return io.ReadAll(r)
	}
	timer := time.AfterFunc(limit, cancel)
	defer timer.Stop()
	var out bytes.Buffer
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		out.Write(chunk[:n])
		timer.Reset(limit)
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// Get reads a JSON object with a GET through the profile's proxy and certificate authorities. The client follows redirects with
// httpx.Redirect, so the headers never reach another origin. A failed status or an unfollowed redirect is an error with the status and
// the full body.
func Get(ctx context.Context, env httpx.Env, address string, headers map[string]string, timeout time.Duration) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", Agent)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := httpx.Client(env, timeout).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if response.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", response.StatusCode, string(raw))
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, err
	}
	return reply, nil
}

// Retry is how long a failed catalog read is kept before the service is asked again
const Retry = 30 * time.Second

// Catalogs keeps by key the catalogs that a service reads over the network. A read that worked is kept for its fresh time and a failed
// read for Retry, so a service that is down is not asked again on every call. One read runs for a key at a time, and every caller that
// asks for the key meanwhile gets the answer from that read. A read that failed because its caller's context ended is never kept. When a
// read ends, every catalog past its time is dropped
type Catalogs[T any] struct {
	Retry time.Duration
	mu    sync.Mutex
	kept  map[string]*catalog[T]
}

// catalog is the state for one key. value is the answer from the last read, worked reports whether that read worked, held reports
// whether an answer is kept, at is the end time for that read, fresh is how long an answer that worked stays fresh, and reading closes
// when the running read ends. reading is nil when no read runs
type catalog[T any] struct {
	value   T
	worked  bool
	held    bool
	at      time.Time
	fresh   time.Duration
	reading chan struct{}
}

// live reports whether the entry has an answer to give: an answer is kept and its time is not up
func (c *Catalogs[T]) live(entry *catalog[T], now time.Time) bool {
	life := c.Retry
	if entry.worked {
		life = entry.fresh
	}
	return entry.held && now.Sub(entry.at) < life
}

// Get returns the catalog for the key and keeps a read that worked for fresh. A caller waits for a read that is already running.
func (c *Catalogs[T]) Get(ctx context.Context, key string, fresh time.Duration, read func(ctx context.Context) (T, bool)) T {
	for {
		c.mu.Lock()
		if c.kept == nil {
			c.kept = map[string]*catalog[T]{}
		}
		entry, ok := c.kept[key]
		if !ok {
			entry = &catalog[T]{}
			c.kept[key] = entry
		}
		if c.live(entry, time.Now()) {
			value := entry.value
			c.mu.Unlock()
			return value
		}
		if running := entry.reading; running != nil {
			c.mu.Unlock()
			select {
			case <-running:
				continue
			case <-ctx.Done():
				value, _ := read(ctx)
				return value
			}
		}
		entry.reading, entry.fresh = make(chan struct{}), fresh
		c.mu.Unlock()
		return c.read(ctx, entry, read)
	}
}

// read runs the read that Get started for the entry and keeps its answer unless the read failed because the context ended. It then
// releases the callers that wait for the read and drops every other catalog past its time
func (c *Catalogs[T]) read(ctx context.Context, entry *catalog[T], read func(ctx context.Context) (T, bool)) T {
	var value T
	var worked, done bool
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if done && (worked || ctx.Err() == nil) {
			entry.value, entry.worked, entry.held, entry.at = value, worked, true, time.Now()
		}
		close(entry.reading)
		entry.reading = nil
		now := time.Now()
		for name, other := range c.kept {
			if other.reading == nil && !c.live(other, now) {
				delete(c.kept, name)
			}
		}
	}()
	value, worked = read(ctx)
	done = true
	return value
}

// Object returns a JSON value as an object, or nil when the value is not an object
func Object(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

// List returns the list under the key in an object, or nil when the key has no list
func List(value any, key string) []any {
	list, _ := Object(value)[key].([]any)
	return list
}

// Text returns the trimmed text under the key in an object, or an empty string when the value is not text
func Text(value any, key string) string {
	text, _ := Object(value)[key].(string)
	return strings.TrimSpace(text)
}
