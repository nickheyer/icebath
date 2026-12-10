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

// Adds credentials to requests and reacts to a refusal
type Authenticator interface {
	// Adds credentials to the request, getting them first when none are held
	Prepare(ctx context.Context, req *http.Request) error
	// Reacts to a 401 or 403 answer, true when the request should be sent again
	HandleUnauthorized(ctx context.Context, req *http.Request, resp *http.Response) (bool, error)
}

// How one remote server is reached
type HTTPOptions struct {
	URL     string
	Headers map[string]string
	// Names of the headers the server's settings set, lower cased, dropped on a redirect to another origin when strict
	Configured map[string]bool
	Strict     bool
	// TLS verification: true, false, or a CA bundle path, as a toggle or as text such as off. nil verifies
	SSLVerify any
	// Client certificate: a PEM path holding both, a path with ClientKey, or a list of the certificate and the key. Passphrase opens a
	// protected key
	ClientCert any
	ClientKey  any
	Passphrase string
	// Time limits to open a connection and for an answer to start
	ConnectTimeout time.Duration
	ReadTimeout    time.Duration
	Auth           Authenticator
	// Server name that errors show
	Server string
	// Profile environment, which sets the proxy for the server's requests and the authorities they trust. When nil, requests go direct
	// and trust only the system authorities
	Env httpx.Env
}

// Last 4xx or 5xx a client saw, kept to explain an opaque failure. The client puts URL through Redact and Body through BodyHead before it
// keeps them, so a person or a model can safely read both
type HTTPRejection struct {
	Status int
	Method string
	URL    string
	Body   string
}

// Describe returns the status, the request and the body head of the rejection in one line, or an empty text when there was none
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

// rejectionChars is how many characters of a refusal body an error shows, the head that upstream's rejection recorder keeps
const rejectionChars = 300

// BodyHead returns a body that a server sent with a refusal, fit for a person or a model to read: on one line, through Redact, and then
// cut to rejectionChars characters. Redact runs before the cut, so a cut never leaves part of a secret that the whole secret would have
// matched
func BodyHead(body string) string {
	return strs.Head(Redact(strs.Line(body)), rejectionChars)
}

func (r *rejections) snapshot() HTTPRejection {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// Client is the HTTP client for one remote server, with its TLS, its proxy, the credential boundary on redirects and the last refusal
type Client struct {
	*http.Client
	opts     HTTPOptions
	rejected *rejections
}

// originOf returns the scheme, host name and effective port in an address. An address without a port is on port 443 for https and on
// port 80 for http
func originOf(u *url.URL) httpx.Origin {
	return httpx.BaseOrigin(u.String())
}

// NewClient returns the client for the server in the options. It follows redirects under httpx.Redirecting with keeps, so no credential
// leaves the first address's origin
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

// keeps reports whether a redirect hop keeps the request header once the chain has left the first address's origin (httpx.Redirecting).
// A header that can carry a credential stays with that origin, and so does every header the server's settings set when redirects are
// strict. Every other header follows the redirect, the way the MCP SDK forwards a server's own headers. A hop off the origin that would
// send the message again stops at the redirect, which is then the answer, so a message only ever reaches the origin icebath wrote it to
func (c *Client) keeps(name string) bool {
	return !credential(name) && !(c.opts.Strict && c.opts.Configured[strings.ToLower(name)])
}

// credential reports whether a header can carry a credential for the origin it was set for: Authorization, Proxy-Authorization, a
// cookie, the MCP session id, the Referer, which repeats the address before with any token in its query, or a header with a name that
// says it holds a secret, such as X-Api-Key or X-Auth-Token
func credential(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Proxy-Authorization", "Cookie", "Cookie2", "Mcp-Session-Id", "Referer":
		return true
	}
	return redact.SecretName(strings.ReplaceAll(name, "-", "_"))
}

// Last 4xx or 5xx this client saw
func (c *Client) Rejection() HTTPRejection { return c.rejected.snapshot() }

func drain(body io.ReadCloser) {
	if body == nil {
		return
	}
	io.Copy(io.Discard, io.LimitReader(body, 1<<20))
	body.Close()
}

// Content type of an answer, lowered and without parameters
func ContentType(resp *http.Response) string { return BaseMime(resp.Header.Get("Content-Type")) }

func success(resp *http.Response) bool { return resp.StatusCode >= 200 && resp.StatusCode < 300 }

// Content types a real MCP endpoint answers with
var mcpTypes = map[string]bool{"application/json": true, "text/event-stream": true}

// Non 2xx answer a server gave a transport request
type HTTPStatusError struct {
	Status int
	Method string
	URL    string
	// Body is the answer body: whole and unchanged from a stateless call, and the head BodyHead gives on a transport
	Body string
}

// Error returns the status, the request and the body head for a person or a model to read. The address goes through Redact, because
// a server may have sent it or a query in it may hold a credential, and the body goes through BodyHead
func (e *HTTPStatusError) Error() string {
	detail := fmt.Sprintf("The server answered with HTTP status %d to %s %s", e.Status, e.Method, Redact(e.URL))
	if body := BodyHead(e.Body); body != "" {
		detail += ": " + body
	}
	return "Server returned an error response (" + detail + ")"
}

// A 404 the server gave for a session id it knew
var ErrSessionExpired = errors.New("The MCP session expired on the server.")

// Streamable HTTP transport: one POST per message, answers as JSON or a stream of events, an optional GET stream for server requests
type StreamableHTTP struct {
	client   *Client
	endpoint string
	headers  map[string]string
	recv     chan *Message
	done     chan struct{}
	once     sync.Once
	streams  sync.WaitGroup
	get      sync.Once

	mu        sync.Mutex
	sessionID string
	protocol  string
	err       error
}

// The transport. Nothing is sent before the first message
func StartStreamableHTTP(opts HTTPOptions) (*StreamableHTTP, error) {
	client, err := NewClient(opts)
	if err != nil {
		return nil, err
	}
	t := &StreamableHTTP{client: client, endpoint: opts.URL, headers: map[string]string{}, recv: make(chan *Message, 64), done: make(chan struct{}),
		protocol: HandshakeVersion}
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

// SetProtocolVersion pins the MCP-Protocol-Version header that every later request carries
func (t *StreamableHTTP) SetProtocolVersion(v string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v != "" {
		t.protocol = v
	}
}

// SessionID returns the session id the server assigned, or an empty string when the server is stateless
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

// One request with credentials, sent again once after a refusal the authenticator handled
func (t *StreamableHTTP) send(ctx context.Context, method string, body []byte, accept string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, t.endpoint, reader)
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
			if err := auth.Prepare(ctx, req); err != nil {
				return nil, err
			}
		}
		resp, err := t.client.Do(req)
		if err != nil {
			return nil, err
		}
		if auth == nil || attempt > 0 || resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			return resp, nil
		}
		peek, _ := readCapped(resp.Body, 64<<10, t.endpoint)
		resp.Body.Close()
		t.client.rejected.record(resp, peek)
		resp.Body = io.NopCloser(bytes.NewReader(peek))
		retry, err := auth.HandleUnauthorized(ctx, req, resp)
		if err != nil {
			return nil, err
		}
		if !retry {
			return resp, nil
		}
	}
}

func (t *StreamableHTTP) Send(ctx context.Context, msg *Message) error {
	select {
	case <-t.done:
		return errors.New("The connection closed.")
	default:
	}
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
		t.streams.Add(1)
		go t.pump(resp.Body, msg.ID, false)
		return nil
	default:
		drain(resp.Body)
		if msg.IsNotification() {
			return nil
		}
		return fmt.Errorf("The server answered with a page of type %s, which is not MCP.", excerpt(kind))
	}
}

func (t *StreamableHTTP) deliver(m *Message) {
	select {
	case t.recv <- m:
	case <-t.done:
	}
}

// Reads events into messages until the stream ends, or on a POST stream until the awaited answer came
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

// Opens the optional GET stream the server sends its own requests on
func (t *StreamableHTTP) OpenStream(ctx context.Context) {
	t.get.Do(func() {
		resp, err := t.send(ctx, http.MethodGet, nil, "text/event-stream")
		if err != nil {
			return
		}
		if !success(resp) || ContentType(resp) != "text/event-stream" {
			drain(resp.Body)
			return
		}
		t.streams.Add(1)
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

// Ends the server's session, stops every stream and closes the receive channel
func (t *StreamableHTTP) Close() error {
	t.once.Do(func() {
		close(t.done)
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
