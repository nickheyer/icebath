package generation

import (
	"bytes"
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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name the services are told the calls come from
var Agent = provider.UserAgent("Icebath-Agent")

// Why a JSON request failed, the error the model reads ready in Error
type Failure struct {
	// http, timeout, connection or invalid_json
	Kind  string
	Error string
	// Kind of failure the model reads, such as api_error
	Type string
	// Status and what the service said, for an http failure
	Status  int
	Message string
}

// The failure with the start of an address a setting writes with a reference, as shown, said as written in the place of the start it
// comes to, used, so no failure shows the value of a variable a setting names; the failure itself when the two are the same
func (f *Failure) Said(used, shown string) *Failure {
	if f == nil || used == "" || shown == "" || used == shown {
		return f
	}
	said := *f
	said.Error, said.Message = strings.ReplaceAll(said.Error, used, shown), strings.ReplaceAll(said.Message, used, shown)
	return &said
}

// Message of a failed JSON reply: its error's message, else the first 300 characters of the body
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
	return strs.Head(strings.ToValidUTF8(string(body), "�"), 300)
}

// Posts JSON through the proxy and authorities of the environment, the profile's, and reads the JSON reply, or why it failed: a connect
// limit and a limit on each wait for the service; message words what a failed reply says, Message when nil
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
	response, err := (&http.Client{Transport: transport}).Do(request)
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
	if response.StatusCode >= 400 {
		if message == nil {
			message = Message
		}
		said := message(response.StatusCode, raw)
		return nil, &Failure{Kind: "http", Error: fmt.Sprintf("%s image generation failed (%d): %s", label, response.StatusCode, said), Type: "api_error",
			Status: response.StatusCode, Message: said}
	}
	var reply any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, &Failure{Kind: "invalid_json", Error: fmt.Sprintf("%s returned invalid JSON: %v", label, err), Type: "invalid_response", Message: err.Error()}
	}
	return reply, nil
}

// Failure of a request that got no reply: a limit that ran out, a host that can't be reached, or a broken connection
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

// Body of a reply with every wait for more bounded by the limit, the request cancelled when one runs out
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

// Reads a JSON object from a GET through the proxy and authorities of the environment, the profile's, an error naming the status and the
// head of the body when it failed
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
	if response.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", response.StatusCode, strs.Head(string(raw), 300))
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, err
	}
	return reply, nil
}

// How long a catalog read that failed is kept before the service is asked again
const Retry = 30 * time.Second

// Catalogs a service reads over the network, each kept by its key: a read that worked for Fresh, one that failed for Retry, so a service
// that is down is not asked again on every call. One read of a key runs at a time, and every caller asking for it meanwhile takes its
// answer; a read that failed as its caller's context ended is kept by nobody. Catalogs whose time is up are dropped as each read ends
type Catalogs[T any] struct {
	Fresh, Retry time.Duration
	mu           sync.Mutex
	kept         map[string]*catalog[T]
}

// One key's catalog: the answer of its last read, whether that read worked and when it ended, and the read running now, nil for none
type catalog[T any] struct {
	value   T
	worked  bool
	held    bool
	at      time.Time
	reading chan struct{}
}

// Whether the catalog's answer is one to give: there is one, and its time is not up
func (c *Catalogs[T]) live(entry *catalog[T], now time.Time) bool {
	life := c.Retry
	if entry.worked {
		life = c.Fresh
	}
	return entry.held && now.Sub(entry.at) < life
}

// Catalog of the key: the one kept while its time is not up, else the one read answers, the read reporting whether it worked. A caller
// that finds another reading the key waits for that read; one whose context ends first answers what read answers under that context,
// keeping nothing
func (c *Catalogs[T]) Get(ctx context.Context, key string, read func(ctx context.Context) (T, bool)) T {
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
		entry.reading = make(chan struct{})
		c.mu.Unlock()
		return c.read(ctx, entry, read)
	}
}

// Runs the read of the entry that Get started, keeps its answer unless it failed as the context ended, lets the callers waiting on it go
// on, and drops every other catalog whose time is up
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

// Object of a JSON value, nil for anything else
func Object(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

// List under the key of an object, nil when there is none
func List(value any, key string) []any {
	list, _ := Object(value)[key].([]any)
	return list
}

// Trimmed text under the key of an object, empty when it is no text
func Text(value any, key string) string {
	text, _ := Object(value)[key].(string)
	return strings.TrimSpace(text)
}
