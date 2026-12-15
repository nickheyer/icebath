package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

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
	c.Client = &http.Client{Transport: capped{inner: transport}, CheckRedirect: c.redirect}
	return c, nil
}

// redirect applies the redirect policy (httpx.Redirecting). A redirect the policy stops at ends the request with an unfollowed error,
// except that answering with the redirect itself (http.ErrUseLastResponse) is passed on unchanged, since net/http compares it by value.
func (c *Client) redirect(next *http.Request, via []*http.Request) error {
	err := httpx.Redirecting(c.keeps)(next, via)
	if err == nil || err == http.ErrUseLastResponse {
		return err
	}
	return &unfollowed{err: err}
}

// unfollowed is the error that ends a request at a redirect icebath does not follow. Every hop before it was answered with a redirect, so
// no server acted on the request.
type unfollowed struct{ err error }

func (e *unfollowed) Error() string { return e.err.Error() }

func (e *unfollowed) Unwrap() error { return e.err }

// delivery follows a single try at a request through its client trace, to tell whether the whole request reached the server.
type delivery struct {
	mu    sync.Mutex
	wrote bool
}

// traced returns ctx carrying the trace that keeps d: every connection the try takes, for a retry or a redirect hop, starts it over, and
// writing the whole request marks it written.
func (d *delivery) traced(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn:      func(string) { d.mark(false) },
		WroteRequest: func(info httptrace.WroteRequestInfo) { d.mark(info.Err == nil) },
	})
}

func (d *delivery) mark(wrote bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.wrote = wrote
}

// reached reports whether the server may have a request after its try failed with err: the whole request was written, and err is not a
// redirect icebath does not follow or an answer refused for its declared size under a status that says the server did not act.
func (d *delivery) reached(err error) bool {
	if large, ok := errors.AsType[*oversized](err); ok {
		return !refused(large.status)
	}
	if _, ok := errors.AsType[*unfollowed](err); ok {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.wrote
}

// refused reports whether a server answering with status did not act on the request: a redirect left unfollowed, a client error, or a
// server error that says the request was not handled (not implemented, HTTP version not supported, network sign-in required). Any other
// server error may come after the server acted, such as a failure partway through or a gateway that lost the answer.
func refused(status int) bool {
	switch {
	case status >= 300 && status < 500:
		return true
	case status == http.StatusNotImplemented, status == http.StatusHTTPVersionNotSupported, status == http.StatusNetworkAuthenticationRequired:
		return true
	}
	return false
}

// outcome classifies err, why a request failed: an UnansweredError when the server may have acted on the request, an UnsentError
// otherwise.
func outcome(err error, reached bool) error {
	if reached {
		return &UnansweredError{Err: err}
	}
	return &UnsentError{Err: err}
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

// streamed reports whether resp is an event stream to read: a success other than 202 Accepted or 204 No Content, typed
// text/event-stream.
func streamed(resp *http.Response) bool {
	return success(resp) && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent &&
		ContentType(resp) == "text/event-stream"
}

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

	// Guards the fields below and orders closing done against enterStream, so no stream registers once Close waits on streams
	mu        sync.Mutex
	sessionID string
	protocol  string
	// Streams open in answer to notifications or responses, at most detachedMost
	detached int
	// Why the transport stopped on its own, or nil
	stopped error
}

// Maximum detached SSE streams kept open for server notifications or responses after a 202 acknowledgement
const detachedMost = 4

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
	if t.closing() {
		return false
	}
	t.streams.Add(1)
	return true
}

// detach counts a stream the server opened in answer to a notification or a response, unless detachedMost are already open.
func (t *StreamableHTTP) detach() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.detached >= detachedMost {
		return false
	}
	t.detached++
	return true
}

// attach uncounts a stream detach counted, once it has ended.
func (t *StreamableHTTP) attach() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.detached--
}

// closing reports whether Close has started.
func (t *StreamableHTTP) closing() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

// bound is a response body that releases its request context once it is closed. In net/http the request context governs reading the
// body, so the context has to outlive the call that returned the response.
type bound struct {
	io.ReadCloser
	release func()
}

// Close closes the body and then releases its request context.
func (b *bound) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}

// held wraps resp.Body to invoke release on Close, or calls release immediately if err is non-nil.
func held(resp *http.Response, err error, release func()) (*http.Response, error) {
	if err != nil {
		release()
		return nil, err
	}
	resp.Body = &bound{ReadCloser: resp.Body, release: release}
	return resp, nil
}

// send executes a request with auth headers and retries once if HandleUnauthorized requests it. The response body holds the request
// context until it is closed, and the transport closing ends that context at any time, which aborts a pending request or an open stream.
// When awaited, ctx governs the whole exchange, including the response stream. Otherwise ctx governs the request and any answer other than
// an event stream (streamed), so reading a JSON, accepted, error or unsupported answer stops when ctx ends. An event stream the server
// opens in answer to a notification or a response is server traffic that lives on the transport once the server has answered. When the
// exchange fails, reached reports whether the server may have the request (exchange).
func (t *StreamableHTTP) send(ctx context.Context, method string, body []byte, header http.Header, awaited bool) (resp *http.Response,
	reached bool, err error) {
	work, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.ctx, cancel)
	finish := sync.OnceFunc(func() {
		stop()
		cancel()
	})
	if awaited {
		resp, reached, err = t.exchange(work, work, method, body, header)
		resp, err = held(resp, err, finish)
		return resp, reached, err
	}
	defer finish()
	life, end := context.WithCancelCause(context.WithoutCancel(ctx))
	closed := context.AfterFunc(t.ctx, func() { end(context.Cause(t.ctx)) })
	left := context.AfterFunc(ctx, func() { end(context.Cause(ctx)) })
	resp, reached, err = t.exchange(work, life, method, body, header)
	if err == nil && streamed(resp) {
		left()
	}
	resp, err = held(resp, err, sync.OnceFunc(func() {
		left()
		closed()
		end(nil)
	}))
	return resp, reached, err
}

// exchange runs one request on life, with credentials prepared on work, and retries once if HandleUnauthorized requests it. The body of
// a response it discards is closed before the retry. When it fails, reached reports whether the server may have the request: false when
// the whole request was never written (preparing credentials, connecting, or writing failed), when the server refused it (a redirect
// left unfollowed, an authorization it then could not get, a refusing status declared too large to read), and true otherwise.
func (t *StreamableHTTP) exchange(work, life context.Context, method string, body []byte, header http.Header) (*http.Response, bool,
	error) {
	auth := t.client.opts.Auth
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		sent := &delivery{}
		req, err := http.NewRequestWithContext(sent.traced(life), method, t.endpoint, reader)
		if err != nil {
			return nil, false, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for name, values := range header {
			req.Header[name] = slices.Clone(values)
		}
		t.stamp(req)
		if auth != nil {
			if err := auth.Prepare(work, req); err != nil {
				return nil, false, err
			}
		}
		resp, err := t.client.Do(req)
		if err != nil {
			return nil, sent.reached(err), err
		}
		resp, asked := unchallenged(work, auth, attempt, req, resp)
		if auth == nil || attempt > 0 || resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			return resp, true, nil
		}
		if !asked {
			peek, _ := readCapped(resp.Body, 64<<10, t.endpoint)
			resp.Body.Close()
			t.client.rejected.record(resp, peek)
			resp.Body = io.NopCloser(bytes.NewReader(peek))
		}
		// A client-requested auth challenge replaces a normal response, so the server may have already processed the request.
		retry, err := auth.HandleUnauthorized(work, req, resp)
		if err != nil {
			return nil, asked, err
		}
		if !retry {
			return resp, true, nil
		}
	}
}

// Send posts msg. Every error it returns for a request says whether the server may have acted on it: an UnsentError when the request
// never reached the server whole or the server refused it, an UnansweredError when it reached the server and its answer cannot be read.
func (t *StreamableHTTP) Send(ctx context.Context, msg *Message) error {
	if !t.enterStream() {
		return &UnsentError{Err: errors.New("connection closed")}
	}
	defer t.streams.Done()
	body, err := json.Marshal(msg)
	if err != nil {
		return &UnsentError{Err: err}
	}
	// Only a request awaits an answer. A notification or a response is done once the server accepts it.
	awaited := msg.IsRequest()
	resp, reached, err := t.send(ctx, http.MethodPost, body, http.Header{"Accept": {"application/json, text/event-stream"}}, awaited)
	if err != nil {
		return outcome(err, reached)
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		drain(resp.Body)
		return nil
	}
	if !success(resp) {
		raw, _ := readCapped(resp.Body, 64<<10, t.endpoint)
		resp.Body.Close()
		t.client.rejected.record(resp, raw)
		var failure error = &HTTPStatusError{Status: resp.StatusCode, Method: http.MethodPost, URL: t.endpoint, Body: t.client.Rejection().Body}
		if resp.StatusCode == http.StatusNotFound && t.SessionID() != "" {
			failure = ErrSessionExpired
		}
		return outcome(failure, !refused(resp.StatusCode))
	}
	if msg.Method == MethodInitialize {
		if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
			t.mu.Lock()
			t.sessionID = sid
			t.mu.Unlock()
		}
	}
	// From here the server has accepted the message with a success status, so a failure to read its answer leaves the outcome unknown.
	switch kind := ContentType(resp); kind {
	case "application/json":
		raw, err := readCapped(resp.Body, MaxBodyBytes, t.endpoint)
		resp.Body.Close()
		if err == nil && len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		var msgs []*Message
		if err == nil {
			msgs, err = DecodeMessages(raw)
		}
		if err != nil {
			return &UnansweredError{Err: err}
		}
		for _, m := range msgs {
			t.deliver(m)
		}
		return nil
	case "text/event-stream":
		if !t.enterStream() {
			resp.Body.Close()
			return &UnansweredError{Err: errors.New("connection closed")}
		}
		if awaited {
			go t.pump(ctx, resp.Body, msg.ID, false)
			return nil
		}
		if !t.detach() {
			t.streams.Done()
			resp.Body.Close()
			log.Debug().Str("server", t.client.opts.Server).Int("open", detachedMost).
				Msg("MCP server opened more streams in answer to notifications or responses than are kept open, so this one was closed")
			return nil
		}
		go func() {
			defer t.attach()
			t.pump(t.ctx, resp.Body, nil, false)
		}()
		return nil
	default:
		drain(resp.Body)
		if !awaited {
			return nil
		}
		return &UnansweredError{Err: fmt.Errorf("server returned unsupported Content-Type %s (expected MCP response)", excerpt(kind))}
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

// SSE stream reconnect backoff defaults: initial delay without a server retry hint, exponential factor, max delay,
// minimum server-hinted delay, and consecutive empty reconnect attempts before abandoning a non-persistent stream.
const (
	resumeWait   = time.Second
	resumeGrowth = 1.5
	resumeMost   = 30 * time.Second
	resumeLeast  = 250 * time.Millisecond
	resumeTries  = 5
)

// cursor tracks SSE reconnect position: the last complete event ID and the server's retry hint.
type cursor struct {
	last   string
	retry  time.Duration
	hinted bool
}

// delay returns the wait before reconnect try n, counted from 0: the server's retry hint but never less than resumeLeast, or a time that
// grows with each try.
func (c *cursor) delay(n int) time.Duration {
	if c.hinted {
		return max(c.retry, resumeLeast)
	}
	return grown(n)
}

// grown returns resumeWait grown by resumeGrowth for each of n tries, at most resumeMost. The ceiling applies before the conversion to a
// duration, since the grown value passes the largest duration after a few dozen tries.
func grown(n int) time.Duration {
	return time.Duration(min(float64(resumeWait)*math.Pow(resumeGrowth, float64(n)), float64(resumeMost)))
}

// transient reports whether a refused stream may open on a later try: a server error, rate limiting, or a conflict with a stream the
// server has not yet seen close.
func transient(status int) bool {
	return status >= http.StatusInternalServerError || status == http.StatusTooManyRequests || status == http.StatusConflict
}

// permanent reports whether a failed try to open a stream would fail the same way on every later try: an authorization failure, or an
// answer too large to read.
func permanent(err error) bool { return AuthFailure(err) || errors.Is(err, ErrBodyTooLarge) }

// pump reads SSE events into recv until the awaited POST response arrives or the stream ends permanently.
// Interrupted streams reconnect via GET using the last complete event ID, and standalone streams keep retrying
// transient failures. Oversized events fail POST streams immediately but are skipped on standalone streams.
// An expired standalone session stops the transport via expire. ctx controls the stream and all reconnects.
func (t *StreamableHTTP) pump(ctx context.Context, body io.ReadCloser, awaiting json.RawMessage, standalone bool) {
	defer t.streams.Done()
	at := &cursor{}
	failed := 0
	for {
		heard, answered, err := t.read(body, awaiting, at)
		if answered || ctx.Err() != nil || t.closing() {
			return
		}
		large := errors.Is(err, ErrBodyTooLarge)
		if !standalone && (large || len(awaiting) == 0 || at.last == "") {
			t.unanswered(ctx, awaiting, err)
			return
		}
		if large {
			log.Warn().Str("server", t.client.opts.Server).Str("error", Redact(err.Error())).
				Msg("MCP server sent an event larger than the size limit, so it was dropped")
		}
		if heard {
			failed = 0
		}
		if body, err = t.resume(ctx, at, &failed, err, standalone); body == nil {
			if standalone && ctx.Err() == nil && !t.closing() {
				if errors.Is(err, ErrSessionExpired) {
					t.expire(err)
					return
				}
				log.Warn().Str("server", t.client.opts.Server).Str("error", Redact(err.Error())).
					Msg("MCP server event stream closed and could not be reopened, so server notifications stop")
			}
			t.unanswered(ctx, awaiting, err)
			return
		}
	}
}

// read delivers SSE events from one response body until the awaited response arrives or the body ends, then closes it.
// Updates at in place and returns whether any complete event arrived, whether the awaited response arrived, and the closing error.
func (t *StreamableHTTP) read(body io.ReadCloser, awaiting json.RawMessage, at *cursor) (heard, answered bool, ended error) {
	defer body.Close()
	reader := NewSSEReader(body, MaxBodyBytes, t.endpoint)
	reader.at = at
	for {
		event, err := reader.Next()
		if err != nil {
			return heard, false, err
		}
		heard = heard || !event.cut
		if event.Event != "" && event.Event != "message" || strings.TrimSpace(event.Data) == "" {
			continue
		}
		msgs, err := DecodeMessages([]byte(event.Data))
		if err != nil {
			continue
		}
		// A cut event that decodes lost only its blank line. With its own ID it counts as received. Without one, on a stream that
		// carries IDs, the reconnect replays it whole, so it is not delivered twice.
		if event.cut {
			if !event.named && at.last != "" {
				continue
			}
			heard, at.last = true, event.ID
		}
		for _, m := range msgs {
			t.deliver(m)
			if len(awaiting) > 0 && m.IsResponse() && IDKey(m.ID) == IDKey(awaiting) {
				return true, true, nil
			}
		}
	}
}

// resume reopens an SSE stream via GET with Last-Event-ID, waiting for the server retry hint or exponential backoff.
// Stops on permanent failures, non-SSE replies, context cancellation, transport close, or resumeTries empty attempts
// when persist is false. Standalone streams set persist=true and retry transient failures up to resumeMost backoff
// for the entire session lifetime. ended is the prior stream-closing error.
func (t *StreamableHTTP) resume(ctx context.Context, at *cursor, failed *int, ended error, persist bool) (io.ReadCloser, error) {
	header := http.Header{"Accept": {"text/event-stream"}}
	if at.last != "" {
		header.Set("Last-Event-ID", at.last)
	}
	err := ended
	if err == nil || err == io.EOF {
		err = errors.New("the server ended the stream")
	}
	for persist || *failed < resumeTries {
		wait := at.delay(*failed)
		if *failed >= resumeTries {
			wait = max(wait, grown(*failed-resumeTries))
			if *failed == resumeTries {
				log.Warn().Str("server", t.client.opts.Server).Str("error", Redact(err.Error())).
					Msg("MCP server event stream is not reopening, so server notifications wait until it does")
			}
		}
		timer := time.NewTimer(wait)
		*failed++
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, context.Cause(ctx)
		case <-t.done:
			timer.Stop()
			return nil, errors.New("connection closed")
		}
		resp, _, sent := t.send(ctx, http.MethodGet, nil, header, true)
		if sent != nil {
			if permanent(sent) {
				return nil, sent
			}
			err = sent
			continue
		}
		if streamed(resp) {
			if *failed > resumeTries {
				log.Info().Str("server", t.client.opts.Server).Msg("MCP server event stream reopened, so server notifications arrive again")
			}
			return resp.Body, nil
		}
		raw, _ := readCapped(resp.Body, 64<<10, t.endpoint)
		resp.Body.Close()
		t.client.rejected.record(resp, raw)
		switch {
		case resp.StatusCode == http.StatusNotFound && t.SessionID() != "":
			return nil, ErrSessionExpired
		case success(resp):
			kind := "no Content-Type"
			if declared := ContentType(resp); declared != "" {
				kind = "Content-Type " + excerpt(declared)
			}
			return nil, fmt.Errorf("server answered the event stream request with %s instead of an event stream", kind)
		}
		err = &HTTPStatusError{Status: resp.StatusCode, Method: http.MethodGet, URL: t.endpoint, Body: t.client.Rejection().Body}
		if !transient(resp.StatusCode) {
			return nil, err
		}
	}
	return nil, err
}

// unanswered fails the awaited request after its response stream ended before the server answered it, unless the caller gave up on the
// request or the transport closed. An event too large to read, an authorization failure or an expired session fails the request with
// that error, so the caller handles it as such. Anything else fails it with a connection error. Either way the error is an
// UnansweredError, since the server accepted the request and may have acted on it.
func (t *StreamableHTTP) unanswered(ctx context.Context, awaiting json.RawMessage, err error) {
	if len(awaiting) == 0 || ctx.Err() != nil || t.closing() {
		return
	}
	message := "Connection closed before the server answered."
	if err != nil && err != io.EOF {
		message = "Connection closed before the server answered (" + err.Error() + ")."
	}
	failure := NewErrorResponse(awaiting, CodeConnectionClosed, message)
	cause := error(failure.Error)
	if errors.Is(err, ErrBodyTooLarge) || AuthFailure(err) || errors.Is(err, ErrSessionExpired) {
		cause = err
	}
	failure.cause = &UnansweredError{Err: cause}
	t.deliver(failure)
}

// expire stops the transport on its own once a reopened standalone stream finds that the server ended the session, so the session
// reading it ends and reports why (Err) and is connected again, instead of running on a dead server session without server messages.
func (t *StreamableHTTP) expire(err error) {
	t.mu.Lock()
	if t.stopped == nil {
		t.stopped = err
	}
	t.mu.Unlock()
	log.Warn().Str("server", t.client.opts.Server).Msg("MCP server ended the session, so the connection is closed")
	t.Close()
}

// OpenStream starts opening the optional GET event stream for server-initiated messages in the background. ctx governs the stream.
func (t *StreamableHTTP) OpenStream(ctx context.Context) {
	t.get.Do(func() {
		if !t.enterStream() {
			return
		}
		go t.listen(ctx)
	})
}

// listen opens the standalone GET stream and pumps it. If the server does not support the stream (405) or refuses it permanently,
// the session continues without it. Transient errors (network errors, server errors, rate limits, or conflicts with a closing stream)
// are retried via resume while the session stays active. OpenStream registered this goroutine with t.streams.
func (t *StreamableHTTP) listen(ctx context.Context) {
	resp, _, err := t.send(ctx, http.MethodGet, nil, http.Header{"Accept": {"text/event-stream"}}, true)
	if err == nil {
		if streamed(resp) {
			t.pump(ctx, resp.Body, nil, true)
			return
		}
		if !transient(resp.StatusCode) {
			drain(resp.Body)
			t.streams.Done()
			return
		}
		raw, _ := readCapped(resp.Body, 64<<10, t.endpoint)
		resp.Body.Close()
		t.client.rejected.record(resp, raw)
		err = &HTTPStatusError{Status: resp.StatusCode, Method: http.MethodGet, URL: t.endpoint, Body: t.client.Rejection().Body}
	}
	if permanent(err) || ctx.Err() != nil || t.closing() {
		if ctx.Err() == nil && !t.closing() {
			log.Debug().Str("server", t.client.opts.Server).Str("error", Redact(err.Error())).
				Msg("MCP server event stream could not be opened, so server notifications are not received")
		}
		t.streams.Done()
		return
	}
	failed := 0
	body, err := t.resume(ctx, &cursor{}, &failed, err, true)
	if body == nil {
		if ctx.Err() == nil && !t.closing() {
			if errors.Is(err, ErrSessionExpired) {
				t.expire(err)
				t.streams.Done()
				return
			}
			log.Warn().Str("server", t.client.opts.Server).Str("error", Redact(err.Error())).
				Msg("MCP server event stream could not be opened, so server notifications are not received")
		}
		t.streams.Done()
		return
	}
	t.pump(ctx, body, nil, true)
}

func (t *StreamableHTTP) Receive() <-chan *Message { return t.recv }

// Err returns why the transport stopped on its own (the server ended its session, ErrSessionExpired), or nil while running or after
// Close.
func (t *StreamableHTTP) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stopped
}

func (t *StreamableHTTP) Label() string { return "HTTP" }

// Close terminates the server session, unless the server already ended it, stops active streams, and closes recv.
func (t *StreamableHTTP) Close() error {
	t.once.Do(func() {
		t.mu.Lock()
		close(t.done)
		expired := errors.Is(t.stopped, ErrSessionExpired)
		t.mu.Unlock()
		t.cancel()
		if sid := t.SessionID(); sid != "" && !expired {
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
