package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/calls"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// pingAnswer is the maximum time to wait for a remote server ping response.
const pingAnswer = 15 * time.Second

// Pinger checks whether the remote server is responsive within ctx.
// When nil, idle streams rely only on transport keepalives.
type Pinger func(ctx context.Context, conn *connect.Client) error

// waiting configures the per-call timeout duration and user retry prompt.
type waiting struct {
	wait func() time.Duration
	ask  func(*calls.TimedOut) bool
}

// Waits configures call timeout and retry confirmation for subsequent calls on this window.
// A nil wait keeps the existing timeout callback.
func (w *Window) Waits(wait func() time.Duration, ask func(*calls.TimedOut) bool) {
	if w == nil {
		return
	}
	if wait != nil {
		w.waiting.Store(&waiting{wait: wait, ask: ask})
		return
	}
	for {
		prev := w.waiting.Load()
		next := &waiting{ask: ask}
		if prev != nil {
			next.wait = prev.wait
		}
		if w.waiting.CompareAndSwap(prev, next) {
			return
		}
	}
}

// Pings configures the liveness pinger for idle streams on subsequent connections.
func (w *Window) Pings(ping Pinger) {
	w.pinger.Store(&ping)
}

// ping returns the configured Pinger, or nil if unset.
func (w *Window) ping() Pinger {
	if w == nil {
		return nil
	}
	if ping := w.pinger.Load(); ping != nil {
		return *ping
	}
	return nil
}

// waited returns the configured timeout duration, or 0 if unset.
func (w *Window) waited() time.Duration {
	if w == nil {
		return 0
	}
	if set := w.waiting.Load(); set != nil && set.wait != nil {
		return set.wait()
	}
	return 0
}

// asked prompts the user whether to retry a timed-out call, returning false if unconfigured.
func (w *Window) asked(timed *calls.TimedOut) bool {
	if w == nil {
		return false
	}
	if set := w.waiting.Load(); set != nil && set.ask != nil {
		return set.ask(timed)
	}
	return false
}

// bounds enforces per-call deadlines and idle-stream liveness probes on a single connection.
type bounds struct {
	window *Window
	// served is the server of a settings folder on this computer the connection is bound to, nil for a remote or in-process one.
	served *served
	// Underlying client used for liveness probes.
	client atomic.Pointer[connect.Client]
	// Unix nanosecond timestamp of the last successful response.
	heard atomic.Int64
	// Single-flight liveness probe state.
	mu      sync.Mutex
	probing chan struct{}
	alive   bool
}

// connected wraps transport with window header and timeout/liveness interceptors. bound is the server of a settings folder on this
// computer the connection reaches, whose session opens wait out a restart, or nil.
func connected(transport connect.Transport, window *Window, bound *served) *connect.Client {
	b := &bounds{window: window, served: bound}
	conn := connect.NewClient(transport, window.intercept, b.intercept)
	b.client.Store(conn)
	return conn
}

// intercept applies call deadlines or idle-stream monitoring based on the call class, and carries a session open to a local server
// across a restart of that server.
func (b *bounds) intercept(next connect.ClientFunc) connect.ClientFunc {
	call := b.bounded(next)
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		if b.served != nil && spec.StreamType == connect.StreamTypeUnary && calls.Restartable(spec.Procedure) && ctx.Value(replaying{}) == nil {
			return b.restarts(ctx, spec, call)
		}
		return call(ctx, spec)
	}
}

type probingKey struct{}

// bounded applies call deadlines or idle-stream monitoring based on the call class.
func (b *bounds) bounded(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		if ctx.Value(probingKey{}) != nil {
			return next(ctx, spec)
		}
		wait := b.window.waited()
		class := calls.Of(spec.Procedure, spec.StreamType != connect.StreamTypeUnary)
		if deadline := calls.Deadline(class, wait); deadline > 0 {
			// Respect an earlier caller-supplied deadline without prompting.
			if at, ok := ctx.Deadline(); ok && time.Until(at) <= deadline {
				return next(ctx, spec)
			}
			p := &prompted{bounds: b, parent: ctx, spec: spec, next: next, deadline: deadline}
			if err := p.open(); err != nil {
				return nil, err
			}
			return p, nil
		}
		// Monitor idle streams only when a pinger is configured.
		if quiet := calls.Quiet(class, wait); quiet > 0 && b.window.ping() != nil {
			return b.watch(ctx, spec, next, quiet)
		}
		return next(ctx, spec)
	}
}

// answered records the timestamp of the most recent response.
func (b *bounds) answered() {
	b.heard.Store(time.Now().UnixNano())
}

// answers reports whether the server responded within wait or responds to a single-flight probe.
func (b *bounds) answers(ctx context.Context, wait time.Duration) bool {
	if time.Since(time.Unix(0, b.heard.Load())) < wait {
		return true
	}
	b.mu.Lock()
	if b.probing == nil {
		done := make(chan struct{})
		b.probing = done
		go func() {
			alive := b.probe(wait)
			b.mu.Lock()
			b.alive, b.probing = alive, nil
			b.mu.Unlock()
			close(done)
		}()
	}
	done := b.probing
	b.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alive
}

// probe checks server liveness using the configured pinger within wait.
func (b *bounds) probe(wait time.Duration) bool {
	conn, ping := b.client.Load(), b.window.ping()
	if conn == nil || ping == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), probingKey{}, true), wait)
	defer cancel()
	err := ping(ctx, conn)
	switch connect.CodeOf(err) {
	case connect.CodeDeadlineExceeded, connect.CodeUnavailable, connect.CodeCanceled:
		return false
	}
	alive := err == nil || ctx.Err() == nil
	if alive {
		b.answered()
	}
	return alive
}

// prompted wraps a call with a per-attempt deadline and optional user-confirmed retries.
type prompted struct {
	bounds   *bounds
	parent   context.Context
	spec     connect.Spec
	next     connect.ClientFunc
	deadline time.Duration

	mu      sync.Mutex
	closed  bool
	stream  connect.ClientStream
	attempt context.Context
	cancel  context.CancelFunc
	// Cached request payload and close state for replaying on retry.
	request   any
	sent      bool
	closeSent bool
}

// open starts a new attempt with p.deadline.
func (p *prompted) open() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return context.Canceled
	}
	p.mu.Unlock()
	attempt, cancel := context.WithTimeout(p.parent, p.deadline)
	stream, err := p.next(attempt, p.spec)
	if err != nil {
		cancel()
		return err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		stream.Close()
		cancel()
		return context.Canceled
	}
	p.stream, p.attempt, p.cancel = stream, attempt, cancel
	p.mu.Unlock()
	return nil
}

// now returns the current stream and whether the attempt timed out while the parent context remains active.
func (p *prompted) now() (connect.ClientStream, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stream, errors.Is(p.attempt.Err(), context.DeadlineExceeded) && p.parent.Err() == nil
}

// timedOut returns a DeadlineExceeded error wrapping calls.TimedOut.
func (p *prompted) timedOut() error {
	timed := p.unanswered()
	return connect.NewError(connect.CodeDeadlineExceeded, timed.Error()).WithCause(timed)
}

// unanswered builds a TimedOut summary marking non-repeatable calls as potentially executed.
func (p *prompted) unanswered() *calls.TimedOut {
	repeatable := calls.Repeatable(p.spec.Procedure, p.spec.IdempotencyLevel != connect.IdempotencyUnknown)
	return &calls.TimedOut{Procedure: p.spec.Procedure, Wait: p.deadline, Changes: !repeatable}
}

func (p *prompted) SendHeaders() error {
	stream, _ := p.now()
	return p.failed(stream.SendHeaders())
}

func (p *prompted) Send(msg any) error {
	p.mu.Lock()
	p.request, p.sent = msg, true
	p.mu.Unlock()
	stream, _ := p.now()
	return p.failed(stream.Send(msg))
}

func (p *prompted) CloseSend() error {
	p.mu.Lock()
	p.closeSent = true
	p.mu.Unlock()
	stream, _ := p.now()
	return p.failed(stream.CloseSend())
}

// failed replaces err with timedOut if the attempt deadline expired.
func (p *prompted) failed(err error) error {
	if _, expired := p.now(); err != nil && expired {
		return p.timedOut()
	}
	return err
}

// Receive reads the response, retrying on timeout if the user confirms.
func (p *prompted) Receive(msg any) error {
	for {
		stream, _ := p.now()
		err := stream.Receive(msg)
		if err == nil {
			p.bounds.answered()
			return nil
		}
		_, expired := p.now()
		if errors.Is(err, io.EOF) || !expired {
			return err
		}
		p.mu.Lock()
		request, sent, closeSent := p.request, p.sent, p.closeSent
		p.mu.Unlock()
		// Prompt the user before retrying if the request was already sent.
		if !sent || !p.bounds.window.asked(p.unanswered()) || p.parent.Err() != nil {
			return p.timedOut()
		}
		// Replay the attempt with the original request.
		stream.Close()
		p.mu.Lock()
		p.cancel()
		p.mu.Unlock()
		if err := p.open(); err != nil {
			return err
		}
		stream, _ = p.now()
		if err := stream.Send(request); err != nil {
			return p.failed(err)
		}
		if closeSent {
			if err := stream.CloseSend(); err != nil {
				return p.failed(err)
			}
		}
	}
}

// Close closes the stream and suppresses stream-close errors after an attempt timeout.
func (p *prompted) Close() error {
	p.mu.Lock()
	p.closed = true
	stream, cancel := p.stream, p.cancel
	expired := p.attempt != nil && errors.Is(p.attempt.Err(), context.DeadlineExceeded) && p.parent.Err() == nil
	p.mu.Unlock()
	var err error
	if stream != nil {
		err = stream.Close()
	}
	if cancel != nil {
		cancel()
	}
	if expired {
		return nil
	}
	return err
}

// watched cancels an idle stream if the server stops responding to liveness probes.
type watched struct {
	bounds  *bounds
	spec    connect.Spec
	stream  connect.ClientStream
	attempt context.Context
	cancel  context.CancelCauseFunc
	quiet   time.Duration
	// Unix nanosecond timestamp of last stream activity or server probe.
	last atomic.Int64
}

// watch opens a stream and monitors it for idle timeouts.
func (b *bounds) watch(ctx context.Context, spec connect.Spec, next connect.ClientFunc, quiet time.Duration) (connect.ClientStream, error) {
	attempt, cancel := context.WithCancelCause(ctx)
	stream, err := next(attempt, spec)
	if err != nil {
		cancel(nil)
		return nil, err
	}
	w := &watched{bounds: b, spec: spec, stream: stream, attempt: attempt, cancel: cancel, quiet: quiet}
	w.last.Store(time.Now().UnixNano())
	go w.watch()
	return w, nil
}

// watch polls stream activity every quiet interval and cancels if the server fails to respond.
func (w *watched) watch() {
	timer := time.NewTimer(w.quiet)
	defer timer.Stop()
	for {
		select {
		case <-w.attempt.Done():
			return
		case <-timer.C:
		}
		if since := time.Since(time.Unix(0, w.last.Load())); since < w.quiet {
			timer.Reset(w.quiet - since)
			continue
		}
		if w.bounds.answers(w.attempt, w.quiet) {
			w.last.Store(time.Now().UnixNano())
			timer.Reset(w.quiet)
			continue
		}
		w.cancel(&calls.Silent{Procedure: w.spec.Procedure, Wait: w.quiet})
		return
	}
}

func (w *watched) SendHeaders() error { return w.ended(w.stream.SendHeaders()) }
func (w *watched) Send(msg any) error { return w.ended(w.stream.Send(msg)) }
func (w *watched) CloseSend() error   { return w.ended(w.stream.CloseSend()) }

func (w *watched) Receive(msg any) error {
	err := w.stream.Receive(msg)
	if err == nil {
		now := time.Now().UnixNano()
		w.last.Store(now)
		w.bounds.heard.Store(now)
		return nil
	}
	err = w.ended(err)
	// Stop watching once the stream finishes.
	w.cancel(nil)
	return err
}

func (w *watched) Close() error {
	err := w.stream.Close()
	w.cancel(nil)
	return err
}

// ended maps idle-timeout cancellation to a Connect Unavailable error.
func (w *watched) ended(err error) error {
	if silent, ok := errors.AsType[*calls.Silent](context.Cause(w.attempt)); err != nil && ok {
		return connect.NewError(connect.CodeUnavailable, silent.Error()).WithCause(silent)
	}
	return err
}

// keptAlive returns a dial function that enables TCP keepalives so a dead peer is detected within about wait.
func keptAlive(wait time.Duration) func(ctx context.Context, network, address string) (net.Conn, error) {
	return httpx.Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: wait / 2,
		Interval: max(wait/6, time.Second), Count: 3}})
}

// lively configures HTTP/2 ping timeouts, TCP keepalives, and unencrypted HTTP/2 (h2c) for direct HTTP connections when wait > 0.
func lively(shared *http.Transport, address string, wait time.Duration) *http.Transport {
	if wait = calls.Waited(wait); wait == 0 {
		return shared
	}
	transport := shared.Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: wait, PingTimeout: min(wait, pingAnswer)}
	transport.DialContext = keptAlive(wait)
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" {
		return transport
	}
	// h2c needs a direct connection: a transport without a proxy function always dials directly.
	if transport.Proxy == nil {
		protocols := new(http.Protocols)
		protocols.SetHTTP2(true)
		protocols.SetUnencryptedHTTP2(true)
		transport.Protocols = protocols
		return transport
	}
	if proxy, err := transport.Proxy(&http.Request{URL: parsed}); err == nil && proxy == nil {
		protocols := new(http.Protocols)
		protocols.SetHTTP2(true)
		protocols.SetUnencryptedHTTP2(true)
		transport.Protocols = protocols
	}
	return transport
}
