package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Maximum idle time before an SSE stream is closed as dead.
const sseIdle = 300 * time.Second

// SSE implements the legacy MCP SSE transport (GET event stream paired with POST endpoint).
type SSE struct {
	client  *Client
	stream  string
	headers map[string]string
	recv    chan *Message
	done    chan struct{}
	once    sync.Once
	body    io.ReadCloser
	ready   chan struct{}
	cancel  context.CancelFunc

	mu       sync.Mutex
	endpoint string
	err      error
	readyErr error
}

// StartSSE opens the SSE stream and waits for the endpoint event within connectTimeout.
func StartSSE(ctx context.Context, opts HTTPOptions, connectTimeout time.Duration) (*SSE, error) {
	client, err := NewClient(opts)
	if err != nil {
		return nil, err
	}
	t := &SSE{client: client, stream: opts.URL, headers: opts.Headers, recv: make(chan *Message, 64), done: make(chan struct{}), ready: make(chan struct{})}
	// Keep the stream alive independently of the connect context once opened.
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	t.cancel = cancel
	detach := context.AfterFunc(ctx, cancel)
	defer detach()
	resp, _, err := t.do(streamCtx, http.MethodGet, opts.URL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	if !success(resp) {
		raw, _ := readCapped(resp.Body, 64<<10, opts.URL)
		resp.Body.Close()
		cancel()
		client.rejected.record(resp, raw)
		return nil, &HTTPStatusError{Status: resp.StatusCode, Method: http.MethodGet, URL: opts.URL, Body: client.Rejection().Body}
	}
	if kind := ContentType(resp); kind != "text/event-stream" {
		drain(resp.Body)
		cancel()
		return nil, fmt.Errorf("SSE endpoint returned Content-Type %s instead of text/event-stream", excerpt(kind))
	}
	t.body = resp.Body
	go t.pump(resp.Body)
	select {
	case <-t.ready:
		if t.readyErr != nil {
			t.Close()
			return nil, t.readyErr
		}
		return t, nil
	case <-time.After(connectTimeout):
		t.Close()
		return nil, errors.New("SSE server did not announce a message endpoint before connect timeout")
	case <-ctx.Done():
		t.Close()
		return nil, ctx.Err()
	}
}

// do sends an HTTP request with auth headers and retries once if HandleUnauthorized requests it. When it fails, reached reports whether
// the server may have the request, the way StreamableHTTP.exchange does.
func (t *SSE) do(ctx context.Context, method, target string, body []byte) (*http.Response, bool, error) {
	auth := t.client.opts.Auth
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		sent := &delivery{}
		req, err := http.NewRequestWithContext(sent.traced(ctx), method, target, reader)
		if err != nil {
			return nil, false, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		} else {
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Cache-Control", "no-store")
		}
		for k, v := range t.headers {
			req.Header.Set(k, v)
		}
		if auth != nil {
			if err := auth.Prepare(ctx, req); err != nil {
				return nil, false, err
			}
		}
		resp, err := t.client.Do(req)
		if err != nil {
			return nil, sent.reached(err), err
		}
		resp, asked := unchallenged(ctx, auth, attempt, req, resp)
		if auth == nil || attempt > 0 || resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			return resp, true, nil
		}
		if !asked {
			peek, _ := readCapped(resp.Body, 64<<10, target)
			resp.Body.Close()
			t.client.rejected.record(resp, peek)
			resp.Body = io.NopCloser(bytes.NewReader(peek))
		}
		retry, err := auth.HandleUnauthorized(ctx, req, resp)
		if err != nil {
			return nil, asked, err
		}
		if !retry {
			return resp, true, nil
		}
	}
}

// pump reads SSE events, updates the message endpoint, dispatches messages, and enforces the idle timeout.
func (t *SSE) pump(body io.ReadCloser) {
	defer func() {
		select {
		case <-t.done:
		default:
			t.setErr(errors.New("connection closed"))
		}
		close(t.recv)
	}()
	reader := NewSSEReader(body, MaxBodyBytes, t.stream)
	watchdog := time.AfterFunc(sseIdle, func() {
		t.setErr(errors.New("SSE stream timed out waiting for events"))
		body.Close()
	})
	defer watchdog.Stop()
	announced := false
	announce := func(err error) {
		if !announced {
			announced = true
			t.readyErr = err
			close(t.ready)
		}
	}
	for {
		event, err := reader.Next()
		if err != nil {
			if !announced {
				announce(fmt.Errorf("SSE stream closed before announcing message endpoint: %w", err))
			} else if err != io.EOF {
				t.setErr(err)
			}
			return
		}
		watchdog.Reset(sseIdle)
		switch event.Event {
		case "endpoint":
			resolved, err := sameOrigin(t.stream, event.Data)
			if err != nil {
				announce(err)
				return
			}
			t.mu.Lock()
			t.endpoint = resolved
			t.mu.Unlock()
			announce(nil)
		case "message", "":
			if strings.TrimSpace(event.Data) == "" {
				continue
			}
			msgs, err := DecodeMessages([]byte(event.Data))
			if err != nil {
				continue
			}
			for _, m := range msgs {
				select {
				case t.recv <- m:
				case <-t.done:
					return
				}
			}
		}
	}
}

// sameOrigin resolves endpoint against base and rejects cross-origin targets with a redacted host.
func sameOrigin(base, endpoint string) (string, error) {
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	e, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", err
	}
	resolved := b.ResolveReference(e)
	if originOf(resolved) != originOf(b) {
		return "", fmt.Errorf("server directed messages to %s instead of connected host %s", excerpt(resolved.Host), b.Host)
	}
	return resolved.String(), nil
}

// Send posts msg to the endpoint the server announced, and the answer arrives on the event stream. Every error it returns says whether
// the server may have acted on the message, the way StreamableHTTP.Send does.
func (t *SSE) Send(ctx context.Context, msg *Message) error {
	select {
	case <-t.done:
		return &UnsentError{Err: errors.New("connection closed")}
	default:
	}
	t.mu.Lock()
	endpoint := t.endpoint
	t.mu.Unlock()
	if endpoint == "" {
		return &UnsentError{Err: errors.New("SSE server has not announced a message endpoint yet")}
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return &UnsentError{Err: err}
	}
	resp, reached, err := t.do(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return outcome(err, reached)
	}
	raw, _ := readCapped(resp.Body, 64<<10, endpoint)
	resp.Body.Close()
	if !success(resp) {
		t.client.rejected.record(resp, raw)
		failure := &HTTPStatusError{Status: resp.StatusCode, Method: http.MethodPost, URL: endpoint, Body: t.client.Rejection().Body}
		return outcome(failure, !refused(resp.StatusCode))
	}
	return nil
}

// setErr records the first stop reason, and nothing once Close has started, since closing ends the stream without a failure.
func (t *SSE) setErr(err error) {
	select {
	case <-t.done:
		return
	default:
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		t.err = err
	}
}

func (t *SSE) Receive() <-chan *Message { return t.recv }

func (t *SSE) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *SSE) Label() string { return "SSE" }

func (t *SSE) Rejection() HTTPRejection { return t.client.Rejection() }

func (t *SSE) Close() error {
	t.once.Do(func() {
		close(t.done)
		if t.body != nil {
			t.body.Close()
		}
		if t.cancel != nil {
			t.cancel()
		}
		t.client.CloseIdleConnections()
	})
	return nil
}
