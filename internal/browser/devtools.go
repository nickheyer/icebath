package browser

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Transports of the DevTools requests of each environment, by the transport httpx shares among environments of the same proxy and
// authorities
var devtoolsTransports sync.Map

// Transport of DevTools requests made in the environment, such as a profile's: its proxy for every host but loopback, which a local
// browser always is, and the authorities it trusts, shared by every environment that sets the same
func DevToolsTransport(env httpx.Env) *http.Transport {
	shared := httpx.Transport(env)
	if kept, ok := devtoolsTransports.Load(shared); ok {
		return kept.(*http.Transport)
	}
	transport := shared.Clone()
	proxy := shared.Proxy
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if httpx.Loopback(req.URL.Hostname()) {
			return nil, nil
		}
		return proxy(req)
	}
	kept, _ := devtoolsTransports.LoadOrStore(shared, transport)
	return kept.(*http.Transport)
}

// Transport of the DevTools endpoints of this machine, never through a proxy
var LocalDevTools = &http.Transport{Proxy: nil, IdleConnTimeout: 30 * time.Second, MaxIdleConnsPerHost: 2, DialContext: httpx.Dial}

// A websocket to a DevTools endpoint
type socket struct {
	conn  *websocket.Conn
	url   string
	write sync.Mutex
}

// A websocket failure: the connection dropped, was refused or never finished its handshake
type SocketError struct{ err error }

func (e *SocketError) Error() string { return e.err.Error() }
func (e *SocketError) Unwrap() error { return e.err }

// Opens a websocket to the endpoint within the context's deadline, through the proxy of the environment and trusting its authorities,
// messages up to max bytes when max is positive
func dialSocket(ctx context.Context, env httpx.Env, endpoint string, maxMessage int64) (*socket, error) {
	dialer := websocket.Dialer{Proxy: DevToolsTransport(env).Proxy, TLSClientConfig: &tls.Config{RootCAs: httpx.Roots(env), MinVersion: tls.VersionTLS12},
		HandshakeTimeout: 10 * time.Second, NetDialContext: httpx.Dial}
	conn, resp, err := dialer.DialContext(ctx, endpoint, nil)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return nil, &SocketError{fmt.Errorf("server rejected WebSocket connection: HTTP %d", resp.StatusCode)}
		}
		return nil, &SocketError{err}
	}
	if maxMessage > 0 {
		conn.SetReadLimit(maxMessage)
	}
	return &socket{conn: conn, url: endpoint}, nil
}

func (s *socket) send(ctx context.Context, payload []byte) error {
	s.write.Lock()
	defer s.write.Unlock()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(30 * time.Second)
	}
	s.conn.SetWriteDeadline(deadline)
	if err := s.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		return &SocketError{err}
	}
	return nil
}

// Next message, given up at the context's end
func (s *socket) read(ctx context.Context) ([]byte, error) {
	if deadline, ok := ctx.Deadline(); ok {
		s.conn.SetReadDeadline(deadline)
	} else {
		s.conn.SetReadDeadline(time.Time{})
	}
	stop := context.AfterFunc(ctx, func() { s.conn.SetReadDeadline(time.Now()) })
	defer stop()
	_, data, err := s.conn.ReadMessage()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &SocketError{err}
	}
	return data, nil
}

// Closes with a normal close frame, the socket shut whatever the peer does
func (s *socket) close() {
	s.write.Lock()
	s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	s.write.Unlock()
	s.conn.Close()
}

// A protocol error reply to one command
type ProtocolError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *ProtocolError) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("CDP error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("CDP error %d: %s", e.Code, e.Message)
}

// A command whose connection dropped before its reply
var ErrClosed = errors.New("CDP connection closed before reply")

// One protocol event and the flattened session it fired on
type Event struct {
	Method    string
	Params    json.RawMessage
	SessionID string
}

type message struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *ProtocolError  `json:"error,omitempty"`
}

type reply struct {
	result json.RawMessage
	err    error
}

// Commands and events of the DevTools protocol over one websocket, which the browser tools and every feature that drives a Chromium of
// its own speak through
type DevTools struct {
	ws       *socket
	next     atomic.Int64
	mu       sync.Mutex
	pending  map[int64]chan reply
	handlers map[int64]func(Event)
	sub      int64
	done     chan struct{}
}

// Connects to a DevTools websocket in the environment and starts reading it
func Dial(ctx context.Context, env httpx.Env, endpoint string, maxMessage int64) (*DevTools, error) {
	ws, err := dialSocket(ctx, env, endpoint, maxMessage)
	if err != nil {
		return nil, err
	}
	d := &DevTools{ws: ws, pending: map[int64]chan reply{}, handlers: map[int64]func(Event){}, done: make(chan struct{})}
	go d.loop()
	return d, nil
}

// Whether the connection still reads
func (d *DevTools) Alive() bool {
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

// Closed once the connection stopped reading
func (d *DevTools) Done() <-chan struct{} {
	return d.done
}

// Hands replies to the callers that wait on them and events to every handler, until the socket fails
func (d *DevTools) loop() {
	for {
		data, err := d.ws.read(context.Background())
		if err != nil {
			break
		}
		var msg message
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			d.mu.Lock()
			ch := d.pending[msg.ID]
			delete(d.pending, msg.ID)
			d.mu.Unlock()
			if ch == nil {
				continue
			}
			if msg.Error != nil {
				ch <- reply{err: msg.Error}
			} else {
				ch <- reply{result: msg.Result}
			}
			continue
		}
		if msg.Method == "" {
			continue
		}
		d.mu.Lock()
		handlers := make([]func(Event), 0, len(d.handlers))
		for _, h := range d.handlers {
			handlers = append(handlers, h)
		}
		d.mu.Unlock()
		for _, h := range handlers {
			h(Event{Method: msg.Method, Params: msg.Params, SessionID: msg.SessionID})
		}
	}
	d.mu.Lock()
	for id, ch := range d.pending {
		ch <- reply{err: ErrClosed}
		delete(d.pending, id)
	}
	d.mu.Unlock()
	close(d.done)
}

// Sends one command, on the flattened session when given, and waits for its reply
func (d *DevTools) Call(ctx context.Context, method string, params any, session string) (json.RawMessage, error) {
	if !d.Alive() {
		return nil, ErrClosed
	}
	id := d.next.Add(1)
	if params == nil {
		params = map[string]any{}
	}
	msg := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		msg["sessionId"] = session
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	ch := make(chan reply, 1)
	d.mu.Lock()
	d.pending[id] = ch
	d.mu.Unlock()
	drop := func() {
		d.mu.Lock()
		delete(d.pending, id)
		d.mu.Unlock()
	}
	if err := d.ws.send(ctx, payload); err != nil {
		drop()
		return nil, err
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-ctx.Done():
		drop()
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	case <-d.done:
		return nil, ErrClosed
	}
}

// Command under a deadline of its own
func (d *DevTools) Within(method string, params any, session string, timeout time.Duration) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.Call(ctx, method, params, session)
}

// Adds an event handler and answers its removal
func (d *DevTools) On(fn func(Event)) func() {
	d.mu.Lock()
	d.sub++
	id := d.sub
	d.handlers[id] = fn
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		delete(d.handlers, id)
		d.mu.Unlock()
	}
}

// Closes the connection and waits for its reader to end
func (d *DevTools) Close() {
	d.ws.close()
	select {
	case <-d.done:
	case <-time.After(2 * time.Second):
	}
}
