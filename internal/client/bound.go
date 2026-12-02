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

// Longest a ping of the connection to a server elsewhere waits for its answer before the connection counts as lost
const pingAnswer = 15 * time.Second

// Asks the server over the connection whether it still answers, within the context: nil, or any refusal, when it answered. The window is
// handed one by whoever knows the server's services (main.go hands over the server facet's); with none, a stream is never let go for
// going quiet, and its connection is kept alive by its transport alone
type Pinger func(ctx context.Context, conn *connect.Client) error

// What the calls of a window wait as the window says: the wait set, read as each call is made, and what asks the person whether a call
// its server did not answer in time goes again, false for one given up; a window with no one to ask gives such a call up at once
type waiting struct {
	wait func() time.Duration
	ask  func(*calls.TimedOut) bool
}

// Has the calls of the window wait as the wait set says from the next one on, and ask the person through ask about a call its server did
// not answer in time
func (w *Window) Waits(wait func() time.Duration, ask func(*calls.TimedOut) bool) {
	w.waiting.Store(&waiting{wait: wait, ask: ask})
}

// Has the streams of the window's connections asked after through the pinger once they went quiet, from the next stream on
func (w *Window) Pings(ping Pinger) {
	w.pinger.Store(&ping)
}

// The pinger the window was handed, nil for none
func (w *Window) ping() Pinger {
	if w == nil {
		return nil
	}
	if ping := w.pinger.Load(); ping != nil {
		return *ping
	}
	return nil
}

// The wait set for the calls of the window, none for a window that sets none
func (w *Window) waited() time.Duration {
	if w == nil {
		return 0
	}
	if set := w.waiting.Load(); set != nil && set.wait != nil {
		return set.wait()
	}
	return 0
}

// Whether the call its server did not answer in time goes again, as the person says; false where no one is asked
func (w *Window) asked(timed *calls.TimedOut) bool {
	if w == nil {
		return false
	}
	if set := w.waiting.Load(); set != nil && set.ask != nil {
		return set.ask(timed)
	}
	return false
}

// How the calls of one connection of a window wait: a call answered at once is given up once the wait passed, a call long by its nature
// waits as long as it takes, and a stream that sent nothing for the wait is let go once its server does not answer either, which is asked
// once at a time for every stream of the connection
type bounds struct {
	window *Window
	// The connection, which asks the server whether it still answers
	client atomic.Pointer[connect.Client]
	// When a call of the connection was last answered, in nanoseconds of the Unix epoch
	heard atomic.Int64
	// The asking going on, closed once it is answered, and what it found
	mu      sync.Mutex
	probing chan struct{}
	alive   bool
}

// Connection of a window through the transport, its calls named and bounded as the window says
func connected(transport connect.Transport, window *Window) *connect.Client {
	b := &bounds{window: window}
	conn := connect.NewClient(transport, window.intercept, b.intercept)
	b.client.Store(conn)
	return conn
}

// Bounds each call of the connection as its class says, under the wait the window sets now
func (b *bounds) intercept(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		wait := b.window.waited()
		class := calls.Of(spec.Procedure, spec.StreamType != connect.StreamTypeUnary)
		if deadline := calls.Deadline(class, wait); deadline > 0 {
			// A deadline of the caller's own that comes first stands, and nobody is asked about it
			if at, ok := ctx.Deadline(); ok && time.Until(at) <= deadline {
				return next(ctx, spec)
			}
			p := &prompted{bounds: b, parent: ctx, spec: spec, next: next, deadline: deadline}
			if err := p.open(); err != nil {
				return nil, err
			}
			return p, nil
		}
		// A stream is watched only where the window can ask after its server
		if quiet := calls.Quiet(class, wait); quiet > 0 && b.window.ping() != nil {
			return b.watch(ctx, spec, next, quiet)
		}
		return next(ctx, spec)
	}
}

// Notes that a call of the connection was answered now
func (b *bounds) answered() {
	b.heard.Store(time.Now().UnixNano())
}

// Whether the server of the connection still answers: so when a call was answered within the wait, else as it answers being asked now,
// within the wait. One asking goes on at a time, its answer shared by every stream that asked meanwhile; a context that ends first takes
// the server as answering, so nothing is let go for it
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

// Asks the server how it is through the window's pinger, within the wait: it answers when it says anything at all, a refusal included, and
// does not when the wait passed or nothing reached it. With no pinger or no connection yet it counts as answering
func (b *bounds) probe(wait time.Duration) bool {
	conn, ping := b.client.Load(), b.window.ping()
	if conn == nil || ping == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	err := ping(ctx, conn)
	switch connect.CodeOf(err) {
	case connect.CodeDeadlineExceeded, connect.CodeUnavailable, connect.CodeCanceled:
		return false
	}
	return err == nil || ctx.Err() == nil
}

// A call answered at once, given up once its deadline passed: the person is asked whether it goes again, and it goes again as it went, its
// caller none the wiser but for the time it took
type prompted struct {
	bounds   *bounds
	parent   context.Context
	spec     connect.Spec
	next     connect.ClientFunc
	deadline time.Duration

	mu      sync.Mutex
	stream  connect.ClientStream
	attempt context.Context
	cancel  context.CancelFunc
	// The request the call sent and whether it closed its side, which a call that goes again sends and closes again
	request   any
	sent      bool
	closeSent bool
}

// Opens the call once more with a deadline of its own
func (p *prompted) open() error {
	attempt, cancel := context.WithTimeout(p.parent, p.deadline)
	stream, err := p.next(attempt, p.spec)
	if err != nil {
		cancel()
		return err
	}
	p.mu.Lock()
	p.stream, p.attempt, p.cancel = stream, attempt, cancel
	p.mu.Unlock()
	return nil
}

// The stream of the call as it is now, and whether its deadline passed while its caller still waits
func (p *prompted) now() (connect.ClientStream, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stream, errors.Is(p.attempt.Err(), context.DeadlineExceeded) && p.parent.Err() == nil
}

// Why the call was given up, as its caller reads it: a failure of the deadline, in words that name the call and the wait
func (p *prompted) timedOut() error {
	timed := p.unanswered()
	return connect.NewError(connect.CodeDeadlineExceeded, timed.Error()).WithCause(timed)
}

// The call as one its server did not answer in time: one that may change something, as calls.Repeatable has it, is said to have perhaps
// been done already, both where the person is asked whether it goes again and where it is given up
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

// The error of a step of the call, the deadline's own words once it passed
func (p *prompted) failed(err error) error {
	if _, expired := p.now(); err != nil && expired {
		return p.timedOut()
	}
	return err
}

// Reads the answer; a call its server did not answer in time goes again for as long as the person asks it to, else is given up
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
		// The person is asked knowing whether it may have been done already, and alone decides that it goes again
		if !sent || !p.bounds.window.asked(p.unanswered()) || p.parent.Err() != nil {
			return p.timedOut()
		}
		// The call goes again, as it went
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

// Lets the call go; a call given up for its deadline closes without a word of its own, its caller told why already
func (p *prompted) Close() error {
	stream, expired := p.now()
	err := stream.Close()
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	if expired {
		return nil
	}
	return err
}

// A stream that is let go once it sent nothing for the quiet and its server does not answer either
type watched struct {
	bounds  *bounds
	spec    connect.Spec
	stream  connect.ClientStream
	attempt context.Context
	cancel  context.CancelCauseFunc
	quiet   time.Duration
	// When the stream last sent something or its server last answered for it, in nanoseconds of the Unix epoch
	last atomic.Int64
}

// Opens the stream, watched for as long as it is open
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

// Looks at the stream every quiet: one that sent nothing since has its server asked whether it still answers, an answer counting as
// something sent, and is let go, its reader told why, when the server does not answer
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
	// A stream that ended is watched no more
	w.cancel(nil)
	return err
}

func (w *watched) Close() error {
	err := w.stream.Close()
	w.cancel(nil)
	return err
}

// The error of a step of the stream, the words of its going quiet when that is why it ended
func (w *watched) ended(err error) error {
	if silent, ok := errors.AsType[*calls.Silent](context.Cause(w.attempt)); err != nil && ok {
		return connect.NewError(connect.CodeUnavailable, silent.Error()).WithCause(silent)
	}
	return err
}

// The transport of a window's connection to a server elsewhere: the environment's, with a liveness of its own under the wait set as the
// window opens. Each connection is pinged once it brought nothing for the wait and lost once a ping goes unanswered, over HTTP/2: over TLS
// as the server offers it, and in the clear with the server addressed directly, which icebath's server speaks. The connection's sockets
// are kept alive to the same end where HTTP/1 carries them. None set keeps the environment's transport as it is
func lively(shared *http.Transport, address string, wait time.Duration) *http.Transport {
	if wait = calls.Waited(wait); wait == 0 {
		return shared
	}
	transport := shared.Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: wait, PingTimeout: min(wait, pingAnswer)}
	transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAliveConfig: net.KeepAliveConfig{Enable: true,
		Idle: wait / 2, Interval: max(wait/6, time.Second), Count: 3}})
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" || transport.Proxy == nil {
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
