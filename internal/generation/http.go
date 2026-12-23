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
	"sync/atomic"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// MaxReply caps HTTP JSON replies read from generation APIs, and MaxVideo caps downloaded video payloads.
const (
	MaxReply = 64 << 20
	MaxVideo = 200 << 20
)

// TooLarge reports that an HTTP response exceeded its allowed byte limit.
type TooLarge struct {
	Most int64
}

func (e *TooLarge) Error() string {
	if e.Most >= 1<<20 {
		return fmt.Sprintf("The response exceeded the %d MB limit.", e.Most>>20)
	}
	return fmt.Sprintf("The response exceeded the %d-byte limit.", e.Most)
}

// Agent is the HTTP User-Agent sent to generation services.
var Agent = sync.OnceValue(func() string { return provider.UserAgent("Icebath-Agent") })

// Failure describes a failed generation JSON request.
type Failure struct {
	// Kind is request, http, timeout, unreachable, connection, or invalid_json.
	Kind  string
	Error string
	// Type is the error category returned to the model (e.g., api_error).
	Type string
	// Status and Message are the HTTP status code and error message for http failures.
	Status  int
	Message string
}

// Said returns a copy of f with occurrences of used replaced by shown to avoid leaking expanded env var values.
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

// Post sends payload as JSON via the profile's HTTP proxy and CA settings and parses the JSON response.
// Custom headers are stripped on cross-origin redirects, and cross-origin 307/308 redirects fail without reposting.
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
	request.Header.Set("User-Agent", Agent())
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
	raw, err := Idle(response.Body, read, MaxReply, cancel)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, transportFailure(err, label, read)
		}
		if large, ok := errors.AsType[*TooLarge](err); ok {
			return nil, &Failure{Kind: "connection", Error: fmt.Sprintf("%s: %s", label, large.Error()), Type: "invalid_response", Message: large.Error()}
		}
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

// moved returns a description if response is a cross-origin redirect that was not followed, or an empty string otherwise.
func moved(response *http.Response) string {
	if response.StatusCode < 300 || response.StatusCode > 399 || response.Request == nil {
		return ""
	}
	target, err := response.Location()
	if err != nil || httpx.SameBaseOrigin(response.Request.URL.String(), target.String()) {
		return ""
	}
	shown := url.URL{Scheme: target.Scheme, Host: target.Host, Path: target.Path}
	return fmt.Sprintf("redirected to cross-origin URL %s, which does not receive the request body or credentials",
		shown.String())
}

// transportFailure classifies request transport errors as timeout, unreachable, or connection failures.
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

// Idle reads r to EOF, resetting the cancel timer after each read up to limit and refusing bodies larger than most bytes when most > 0.
func Idle(r io.Reader, limit time.Duration, most int64, cancel context.CancelFunc) ([]byte, error) {
	if limit <= 0 {
		if most <= 0 {
			return io.ReadAll(r)
		}
		raw, err := io.ReadAll(io.LimitReader(r, most+1))
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) > most {
			return nil, &TooLarge{Most: most}
		}
		return raw, nil
	}
	var timedOut atomic.Bool
	timer := time.AfterFunc(limit, func() {
		timedOut.Store(true)
		if cancel != nil {
			cancel()
		}
	})
	defer timer.Stop()
	var out bytes.Buffer
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if most > 0 && int64(out.Len())+int64(n) > most {
				if cancel != nil {
					cancel()
				}
				return nil, &TooLarge{Most: most}
			}
			out.Write(chunk[:n])
			timer.Reset(limit)
		}
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			if timedOut.Load() {
				return nil, context.DeadlineExceeded
			}
			return nil, err
		}
	}
}

// Get fetches and decodes a JSON object via the profile's proxy and CA settings, stripping headers on cross-origin redirects.
func Get(ctx context.Context, env httpx.Env, address string, headers map[string]string, timeout time.Duration) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", Agent())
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

// Retry is the cache TTL for failed catalog fetches.
const Retry = 30 * time.Second

// Catalogs caches network-fetched catalogs per key, coalescing concurrent reads.
// Successful reads are cached for their fresh duration and failures for Retry (unless canceled).
type Catalogs[T any] struct {
	Retry time.Duration
	mu    sync.Mutex
	kept  map[string]*catalog[T]
}

// catalog stores the cached entry and in-flight fetch state for a key.
type catalog[T any] struct {
	value   T
	worked  bool
	held    bool
	at      time.Time
	fresh   time.Duration
	reading chan struct{}
}

// live reports whether entry has a non-expired cached value.
func (c *Catalogs[T]) live(entry *catalog[T], now time.Time) bool {
	life := c.Retry
	if entry.worked {
		life = entry.fresh
	}
	return entry.held && now.Sub(entry.at) < life
}

// Get returns the cached catalog for key, refreshing it if expired or coalescing with an active fetch.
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

// read executes the catalog fetch, stores the result (unless canceled), wakes waiters, and prunes expired entries.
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

// Object casts value to a JSON object, or returns nil.
func Object(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

// List returns the JSON array at key in value, or nil.
func List(value any, key string) []any {
	list, _ := Object(value)[key].([]any)
	return list
}

// Text returns the trimmed string at key in value, or an empty string.
func Text(value any, key string) string {
	text, _ := Object(value)[key].(string)
	return strings.TrimSpace(text)
}
