package mcp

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

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Authenticator attaches credentials to requests and handles authorization failures.
type Authenticator interface {
	// Prepare attaches credentials to req, acquiring them first if needed.
	Prepare(ctx context.Context, req *http.Request) error
	// HandleUnauthorized reacts to a 401 or 403 response and reports whether to retry the request.
	HandleUnauthorized(ctx context.Context, req *http.Request, resp *http.Response) (bool, error)
}

// challenger is an Authenticator that may start authorization on a successful anonymous response.
type challenger interface {
	Unchallenged(ctx context.Context) bool
}

// unchallenged replaces a successful anonymous first response with a bare 401 when auth asks to authorize anyway, so a server that
// never challenges still gets the sign-in the user started. The real body is closed unread, since an event stream may stay open.
func unchallenged(ctx context.Context, auth Authenticator, attempt int, req *http.Request, resp *http.Response) (*http.Response, bool) {
	asker, ok := auth.(challenger)
	if !ok || attempt > 0 || resp.StatusCode < 200 || resp.StatusCode >= 300 || !asker.Unchallenged(ctx) {
		return resp, false
	}
	resp.Body.Close()
	return &http.Response{Status: "401 Unauthorized", StatusCode: http.StatusUnauthorized, Proto: resp.Proto, ProtoMajor: resp.ProtoMajor,
		ProtoMinor: resp.ProtoMinor, Header: http.Header{}, Body: http.NoBody, Request: req}, true
}

// HTTPOptions configures how a remote MCP server is reached.
type HTTPOptions struct {
	URL     string
	Headers map[string]string
	// Lowercase header names configured on the server; stripped on cross-origin redirects when Strict is true.
	Configured map[string]bool
	Strict     bool
	// TLS verification: true, false, CA bundle path, or string toggle; nil enables verification.
	SSLVerify any
	// Client certificate PEM path (combined or paired with ClientKey) or a 2-element [cert, key] list.
	ClientCert any
	ClientKey  any
	Passphrase string
	// Connection and response-header timeouts.
	ConnectTimeout time.Duration
	ReadTimeout    time.Duration
	Auth           Authenticator
	// Server name shown in errors.
	Server string
	// Profile environment used for proxy settings and trust roots; nil uses direct connections and system roots.
	Env httpx.Env
}

// HTTPRejection records the last 4xx or 5xx response with redacted URL and single-line excerpted body.
type HTTPRejection struct {
	Status int
	Method string
	URL    string
	Body   string
}

// Describe formats the rejection status, method, URL, and body excerpt as a single line, or returns "" if none.
func (r HTTPRejection) Describe() string {
	if r.Status == 0 {
		return ""
	}
	detail := fmt.Sprintf("HTTP status %d to %s %s", r.Status, r.Method, r.URL)
	if r.Body != "" {
		detail += ": " + r.Body
	}
	return detail
}

type rejections struct {
	mu   sync.Mutex
	last HTTPRejection
}

func (r *rejections) record(resp *http.Response, body []byte) {
	if resp == nil || resp.StatusCode < 400 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = HTTPRejection{Status: resp.StatusCode, Method: resp.Request.Method, URL: Redact(resp.Request.URL.String()), Body: BodyHead(string(body))}
}

// Maximum characters retained from an HTTP error response body.
const rejectionChars = 300

// BodyHead collapses whitespace, redacts secrets and TAG characters, and truncates to rejectionChars.
func BodyHead(body string) string {
	return strs.Head(Redact(strs.Line(body)), rejectionChars)
}

func (r *rejections) snapshot() HTTPRejection {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// Client wraps an http.Client for one remote server with TLS, proxy, redirect credential guards, and rejection tracking.
type Client struct {
	*http.Client
	opts     HTTPOptions
	rejected *rejections
}

// originOf returns the scheme, hostname, and effective port (443 for https, 80 for http) for u.
func originOf(u *url.URL) httpx.Origin {
	return httpx.BaseOrigin(u.String())
}

// NewClient creates an HTTP client configured for opts, stripping credentials on cross-origin redirects.
func NewClient(opts HTTPOptions) (*Client, error) {
	if _, err := url.Parse(opts.URL); err != nil {
		return nil, err
	}
	env := opts.Env
	if env == nil {
		env = func(string) string { return "" }
	}
	tlsConfig, err := tlsConfig(env, opts.Server, opts.SSLVerify, opts.ClientCert, opts.ClientKey, opts.Passphrase)
	if err != nil {
		return nil, err
	}
	connect := cmp.Or(opts.ConnectTimeout, 30*time.Second)
	transport := &http.Transport{
		Proxy:                 httpx.Proxy(env),
		DialContext:           httpx.Dialing(&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}),
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   connect,
		ResponseHeaderTimeout: cmp.Or(opts.ReadTimeout, 300*time.Second),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
		HTTP2:                 httpx.Lively(),
	}
	c := &Client{opts: opts, rejected: &rejections{}}
	c.Client = &http.Client{Transport: capped{inner: transport}, CheckRedirect: httpx.Redirecting(c.keeps)}
	return c, nil
}

// keeps reports whether a header may follow a cross-origin redirect; credential headers and strict configured headers are dropped.
func (c *Client) keeps(name string) bool {
	return !credential(name) && !(c.opts.Strict && c.opts.Configured[strings.ToLower(name)])
}

// credential reports whether a header may carry credentials (Authorization, cookies, Mcp-Session-Id, Referer, or secret-named headers).
func credential(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Proxy-Authorization", "Cookie", "Cookie2", "Mcp-Session-Id", "Referer":
		return true
	}
	return redact.SecretName(strings.ReplaceAll(name, "-", "_"))
}

// Rejection returns the last 4xx or 5xx response recorded by the client.
func (c *Client) Rejection() HTTPRejection { return c.rejected.snapshot() }

func drain(body io.ReadCloser) {
	if body == nil {
		return
	}
	io.Copy(io.Discard, io.LimitReader(body, 1<<20))
	body.Close()
}

// ContentType returns the lowercase MIME type of resp without parameters.
func ContentType(resp *http.Response) string { return BaseMime(resp.Header.Get("Content-Type")) }

func success(resp *http.Response) bool { return resp.StatusCode >= 200 && resp.StatusCode < 300 }

// Valid content types for an MCP response.
var mcpTypes = map[string]bool{"application/json": true, "text/event-stream": true}

// HTTPStatusError represents a non-2xx HTTP response from an MCP transport.
type HTTPStatusError struct {
	Status int
	Method string
	URL    string
	// Body contains the full response from stateless calls or the BodyHead excerpt on stateful transports.
	Body string
}

// Error formats the HTTP status, redacted URL, and redacted body excerpt.
func (e *HTTPStatusError) Error() string {
	detail := fmt.Sprintf("HTTP status %d from %s %s", e.Status, e.Method, Redact(e.URL))
	if body := BodyHead(e.Body); body != "" {
		detail += ": " + body
	}
	return "Server returned an error response (" + detail + ")"
}

// ErrSessionExpired indicates the server returned 404 for an active session ID.
var ErrSessionExpired = errors.New("MCP session expired on server")

// StreamableHTTP implements the MCP Streamable HTTP transport.
type StreamableHTTP struct {
	client   *Client
	endpoint string
	headers  map[string]string
	ctx      context.Context
	cancel   context.CancelFunc
	recv     chan *Message
	done     chan struct{}
	once     sync.Once
	streams  sync.WaitGroup
	get      sync.Once

	mu        sync.Mutex
	closing   bool
	sessionID string
	protocol  string
	err       error
}

// StartStreamableHTTP initializes a StreamableHTTP transport without sending any request yet.
func StartStreamableHTTP(opts HTTPOptions) (*StreamableHTTP, error) {
	client, err := NewClient(opts)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &StreamableHTTP{client: client, endpoint: opts.URL, headers: map[string]string{}, ctx: ctx, cancel: cancel,
		recv: make(chan *Message, 64), done: make(chan struct{}), protocol: HandshakeVersion}
	for k, v := range opts.Headers {
		if strings.EqualFold(k, "mcp-protocol-version") {
			t.protocol = v
			continue
		}
		t.headers[k] = v
	}
	return t, nil
}

func (t *StreamableHTTP) Rejection() HTTPRejection { return t.client.Rejection() }

// SetProtocolVersion sets the MCP-Protocol-Version header sent on subsequent requests.
func (t *StreamableHTTP) SetProtocolVersion(v string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v != "" {
		t.protocol = v
	}
}

// SessionID returns the server-assigned session ID, or "" for stateless servers.
func (t *StreamableHTTP) SessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

func (t *StreamableHTTP) stamp(req *http.Request) {
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	t.mu.Lock()
	sid, protocol := t.sessionID, t.protocol
	t.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
}

// enterStream registers an active sender or SSE pump under t.mu while the transport remains open.
func (t *StreamableHTTP) enterStream() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	t.streams.Add(1)
	return true
}

// send executes a request with auth headers and retries once if HandleUnauthorized requests it.
func (t *StreamableHTTP) send(ctx context.Context, method string, body []byte, accept string) (*http.Response, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, t.endpoint, reader)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", accept)
		t.stamp(req)
		auth := t.client.opts.Auth
		if auth != nil {
			if err := auth.Prepare(reqCtx, req); err != nil {
				return nil, err
			}
		}
		resp, err := t.client.Do(req)
		if err != nil {
			return nil, err
		}
		resp, asked := unchallenged(reqCtx, auth, attempt, req, resp)
		if auth == nil || attempt > 0 || resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			return resp, nil
		}
		if !asked {
			peek, _ := readCapped(resp.Body, 64<<10, t.endpoint)
			resp.Body.Close()
			t.client.rejected.record(resp, peek)
			resp.Body = io.NopCloser(bytes.NewReader(peek))
		}
		retry, err := auth.HandleUnauthorized(reqCtx, req, resp)
		if err != nil {
			return nil, err
		}
		if !retry {
			return resp, nil
		}
	}
}

func (t *StreamableHTTP) Send(ctx context.Context, msg *Message) error {
	if !t.enterStream() {
		return errors.New("connection closed")
	}
	defer t.streams.Done()
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	resp, err := t.send(ctx, http.MethodPost, body, "application/json, text/event-stream")
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		drain(resp.Body)
		return nil
	}
	if !success(resp) {
		raw, _ := readCapped(resp.Body, 64<<10, t.endpoint)
		resp.Body.Close()
		t.client.rejected.record(resp, raw)
		if resp.StatusCode == http.StatusNotFound && t.SessionID() != "" {
			return ErrSessionExpired
		}
		return &HTTPStatusError{Status: resp.StatusCode, Method: http.MethodPost, URL: t.endpoint, Body: t.client.Rejection().Body}
	}
	if msg.Method == MethodInitialize {
		if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
			t.mu.Lock()
			t.sessionID = sid
			t.mu.Unlock()
		}
	}
	switch kind := ContentType(resp); kind {
	case "application/json":
		raw, err := readCapped(resp.Body, MaxBodyBytes, t.endpoint)
		resp.Body.Close()
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			return err
		}
		msgs, err := DecodeMessages(raw)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			t.deliver(m)
		}
		return nil
	case "text/event-stream":
		if !t.enterStream() {
			resp.Body.Close()
			return errors.New("connection closed")
		}
		go t.pump(resp.Body, msg.ID, false)
		return nil
	default:
		drain(resp.Body)
		if msg.IsNotification() {
			return nil
		}
		return fmt.Errorf("server returned unsupported Content-Type %s (expected MCP response)", excerpt(kind))
	}
}

func (t *StreamableHTTP) deliver(m *Message) {
	select {
	case <-t.done:
		return
	default:
	}
	select {
	case t.recv <- m:
	case <-t.done:
	}
}

// pump reads SSE events into recv until the stream ends or the awaited POST response arrives.
func (t *StreamableHTTP) pump(body io.ReadCloser, awaiting json.RawMessage, standalone bool) {
	defer t.streams.Done()
	defer body.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-t.done:
			body.Close()
		case <-stop:
		}
	}()
	reader := NewSSEReader(body, MaxBodyBytes, t.endpoint)
	for {
		event, err := reader.Next()
		if err != nil {
			if err != io.EOF && (standalone || errors.Is(err, ErrBodyTooLarge)) {
				t.setErr(err)
			}
			return
		}
		if event.Event != "" && event.Event != "message" || strings.TrimSpace(event.Data) == "" {
			continue
		}
		msgs, err := DecodeMessages([]byte(event.Data))
		if err != nil {
			continue
		}
		for _, m := range msgs {
			t.deliver(m)
			if len(awaiting) > 0 && m.IsResponse() && IDKey(m.ID) == IDKey(awaiting) {
				return
			}
		}
	}
}

// OpenStream opens the optional GET SSE stream for server-initiated requests.
func (t *StreamableHTTP) OpenStream(ctx context.Context) {
	t.get.Do(func() {
		if !t.enterStream() {
			return
		}
		defer t.streams.Done()
		resp, err := t.send(ctx, http.MethodGet, nil, "text/event-stream")
		if err != nil {
			return
		}
		if !success(resp) || ContentType(resp) != "text/event-stream" {
			drain(resp.Body)
			return
		}
		if !t.enterStream() {
			resp.Body.Close()
			return
		}
		go t.pump(resp.Body, nil, true)
	})
}

func (t *StreamableHTTP) setErr(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		t.err = err
	}
}

func (t *StreamableHTTP) Receive() <-chan *Message { return t.recv }

func (t *StreamableHTTP) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *StreamableHTTP) Label() string { return "HTTP" }

// Close terminates the server session, stops active streams, and closes recv.
func (t *StreamableHTTP) Close() error {
	t.once.Do(func() {
		t.mu.Lock()
		t.closing = true
		close(t.done)
		t.mu.Unlock()
		t.cancel()
		if sid := t.SessionID(); sid != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.endpoint, nil); err == nil {
				t.stamp(req)
				if t.client.opts.Auth != nil {
					t.client.opts.Auth.Prepare(ctx, req)
				}
				if resp, err := t.client.Do(req); err == nil {
					drain(resp.Body)
				}
			}
			cancel()
		}
		t.client.CloseIdleConnections()
		go func() {
			t.streams.Wait()
			close(t.recv)
		}()
	})
	return nil
}
