package client

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"

	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// Pinger checks within ctx whether the server behind conn answers. Without one, quiet streams rely on transport keepalives alone.
type Pinger func(ctx context.Context, conn *connect.Client) error

// Ping is the Pinger that asks ServerService.Ping, the cheapest call a server answers, even while every session is busy.
func Ping(ctx context.Context, conn *connect.Client) error {
	_, err := serverv1connect.NewServerServiceClient(conn).Ping(ctx, &serverv1.PingRequest{})
	return err
}

// waiting is the per-call wait and what asks the person whether to send a timed-out call again.
type waiting struct {
	wait func() time.Duration
	ask  func(*TimedOut) bool
}

// Waits sets the wait of the calls the window's connections make from now on, and what asks the person whether to send a call that
// timed out again. A nil wait keeps the wait set before.
func (i *Identity) Waits(wait func() time.Duration, ask func(*TimedOut) bool) {
	if i == nil {
		return
	}
	if wait != nil {
		i.waiting.Store(&waiting{wait: wait, ask: ask})
		return
	}
	for {
		prev := i.waiting.Load()
		next := &waiting{ask: ask}
		if prev != nil {
			next.wait = prev.wait
		}
		if i.waiting.CompareAndSwap(prev, next) {
			return
		}
	}
}

// Pings sets the pinger that probes quiet streams of the connections made from now on.
func (i *Identity) Pings(ping Pinger) {
	i.pinger.Store(&ping)
}

// PingAnswer is how long a probe of a quiet stream waits for the server's answer when the window sets no wait of its own (Liveness).
const PingAnswer = pingAnswer

// liveness is how long the window's streams stay quiet before the server is probed, and how long a probe waits for its answer.
type liveness struct {
	quiet, answer func() time.Duration
}

// Liveness sets how long a stream of the window's connections stays quiet before the client probes the server, and how long the probe
// waits for the server's answer, for the streams opened from now on. Either may be any positive wait, and a quiet wait that is not
// positive probes nothing. A nil quiet takes the window's request wait, at least Least, and none while that wait has no limit. A nil
// answer, or one that is not positive, takes PingAnswer.
func (i *Identity) Liveness(quiet, answer func() time.Duration) {
	i.alive.Store(&liveness{quiet: quiet, answer: answer})
}

// lively returns how long a call of class under the request wait stays quiet before the server is probed, 0 for a call that is not a
// stream or a window that waits without a limit, and how long the probe waits for its answer.
func (i *Identity) lively(class Class, wait time.Duration) (quiet, answer time.Duration) {
	if class != Stream {
		return 0, 0
	}
	quiet, answer = Quiet(class, wait), PingAnswer
	if i == nil {
		return quiet, answer
	}
	if set := i.alive.Load(); set != nil {
		if set.quiet != nil {
			quiet = set.quiet()
		}
		if set.answer != nil {
			answer = set.answer()
		}
	}
	if answer <= 0 {
		answer = PingAnswer
	}
	return quiet, answer
}

// ping returns the pinger Pings set, or nil.
func (i *Identity) ping() Pinger {
	if i == nil {
		return nil
	}
	if ping := i.pinger.Load(); ping != nil {
		return *ping
	}
	return nil
}

// waited returns the wait Waits set, or 0.
func (i *Identity) waited() time.Duration {
	if i == nil {
		return 0
	}
	if set := i.waiting.Load(); set != nil && set.wait != nil {
		return set.wait()
	}
	return 0
}

// asked asks the person whether to send the timed-out call again, and is false when Waits set nothing that asks.
func (i *Identity) asked(timed *TimedOut) bool {
	if i == nil {
		return false
	}
	if set := i.waiting.Load(); set != nil && set.ask != nil {
		return set.ask(timed)
	}
	return false
}

// bounds enforces per-call deadlines and quiet-stream liveness probes on one connection.
type bounds struct {
	id *Identity
	// served is the server of a settings folder on this computer the connection is bound to, nil for a remote or in-process one.
	served *served
	// Client the liveness probes are sent over
	client atomic.Pointer[connect.Client]
	// Unix nanosecond time of the last answer
	heard atomic.Int64
	// Single-flight liveness probe
	mu      sync.Mutex
	probing chan struct{}
	alive   bool
}

// connected wraps transport with the window headers of id and the deadline and liveness interceptors. bound is the server of a
// settings folder on this computer the connection reaches, whose session opens wait out a restart, or nil.
func connected(transport connect.Transport, id *Identity, bound *served) *connect.Client {
	b := &bounds{id: id, served: bound}
	conn := connect.NewClient(transport, id.intercept, b.intercept)
	b.client.Store(conn)
	return conn
}

// intercept applies call deadlines or quiet-stream probes by the call's class, and carries a session open to a local server across a
// restart of that server.
func (b *bounds) intercept(next connect.ClientFunc) connect.ClientFunc {
	call := b.bounded(next)
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		if b.served != nil && spec.StreamType == connect.StreamTypeUnary && Restartable(spec) && ctx.Value(replaying{}) == nil {
			return b.restarts(ctx, spec, call)
		}
		return call(ctx, spec)
	}
}

type probingKey struct{}

// bounded applies call deadlines or quiet-stream probes by the call's class.
func (b *bounds) bounded(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		if ctx.Value(probingKey{}) != nil {
			return next(ctx, spec)
		}
		wait := b.id.waited()
		class := Of(spec)
		if deadline := Deadline(class, wait); deadline > 0 {
			// A deadline of the caller's own that ends no later is kept, and the call is never offered again.
			if at, ok := ctx.Deadline(); ok && time.Until(at) <= deadline {
				return next(ctx, spec)
			}
			p := &prompted{bounds: b, parent: ctx, spec: spec, next: next, deadline: deadline}
			if err := p.open(); err != nil {
				return nil, err
			}
			return p, nil
		}
		// Quiet streams are probed only when a pinger is set.
		if quiet, answer := b.id.lively(class, wait); quiet > 0 && b.id.ping() != nil {
			return b.watch(ctx, spec, next, quiet, answer)
		}
		return next(ctx, spec)
	}
}

// answered records the time of the latest answer.
func (b *bounds) answered() {
	b.heard.Store(time.Now().UnixNano())
}

// answers reports whether the server answered within quiet or answers a single-flight probe within answer.
func (b *bounds) answers(ctx context.Context, quiet, answer time.Duration) bool {
	if time.Since(time.Unix(0, b.heard.Load())) < quiet {
		return true
	}
	b.mu.Lock()
	if b.probing == nil {
		done := make(chan struct{})
		b.probing = done
		go func() {
			alive := b.probe(answer)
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

// probe checks within wait whether the server answers the window's pinger.
func (b *bounds) probe(wait time.Duration) bool {
	conn, ping := b.client.Load(), b.id.ping()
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

// prompted wraps a call with a deadline per attempt, and sends it again when the person says so.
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
	// The request and whether the send side was closed, kept to send the call again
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

// now returns the current stream and whether its attempt timed out while the caller still waits.
func (p *prompted) now() (connect.ClientStream, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stream, errors.Is(p.attempt.Err(), context.DeadlineExceeded) && p.parent.Err() == nil
}

// timedOut returns a DeadlineExceeded error carrying the TimedOut of the call.
func (p *prompted) timedOut() error {
	timed := p.unanswered()
	return connect.NewError(connect.CodeDeadlineExceeded, timed.Error()).WithCause(timed)
}

// unanswered returns the TimedOut of the call. Sending it again changes nothing when its request carries a request id the server
// answers a repeated request by, or when its method is repeatable and its request has no place for one. A method that is idempotent
// through its request id does the work again for a request that leaves the id empty, whatever its level says.
func (p *prompted) unanswered() *TimedOut {
	p.mu.Lock()
	request := p.request
	p.mu.Unlock()
	_, identifiable := request.(identified)
	return &TimedOut{Procedure: p.spec.Procedure, Wait: p.deadline, Changes: !keyed(request) && (!Repeatable(p.spec) || identifiable)}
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

// failed replaces err with timedOut when the attempt's deadline passed.
func (p *prompted) failed(err error) error {
	if _, expired := p.now(); err != nil && expired {
		return p.timedOut()
	}
	return err
}

// Receive reads the answer, and sends the call again when it timed out and the person says so.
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
		// The person is asked only when the request was sent, since only then may the server have acted on it.
		if !sent || !p.bounds.id.asked(p.unanswered()) || p.parent.Err() != nil {
			return p.timedOut()
		}
		// A new attempt sends the same request.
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

// Close closes the stream, and drops the error of closing a stream whose attempt timed out.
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

// watched cancels a quiet stream when the server stops answering liveness probes.
type watched struct {
	bounds  *bounds
	spec    connect.Spec
	stream  connect.ClientStream
	attempt context.Context
	cancel  context.CancelCauseFunc
	// quiet is how long the stream stays quiet before the server is probed, and answer how long the probe waits for the server
	quiet, answer time.Duration
	// Unix nanosecond time of the latest stream activity or probe answer
	last atomic.Int64
}

// watch opens a stream and probes the server whenever the stream stays quiet for quiet, waiting answer for the probe's answer.
func (b *bounds) watch(ctx context.Context, spec connect.Spec, next connect.ClientFunc, quiet, answer time.Duration) (connect.ClientStream,
	error) {
	attempt, cancel := context.WithCancelCause(ctx)
	stream, err := next(attempt, spec)
	if err != nil {
		cancel(nil)
		return nil, err
	}
	w := &watched{bounds: b, spec: spec, stream: stream, attempt: attempt, cancel: cancel, quiet: quiet, answer: answer}
	w.last.Store(time.Now().UnixNano())
	go w.watch()
	return w, nil
}

// watch looks at the stream every quiet interval, and cancels it when it stayed quiet and the server does not answer a probe.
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
		if w.bounds.answers(w.attempt, w.quiet, w.answer) {
			w.last.Store(time.Now().UnixNano())
			timer.Reset(w.quiet)
			continue
		}
		w.cancel(&Silent{Procedure: w.spec.Procedure, Wait: w.quiet})
		// Over HTTP/2 a stream whose request side is still open, as a bidirectional one's is, does not end when its context does, so
		// the stream is closed as well, which ends a Receive waiting on the silent server at once.
		w.stream.Close()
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
	// The watch ends with the stream.
	w.cancel(nil)
	return err
}

func (w *watched) Close() error {
	err := w.stream.Close()
	w.cancel(nil)
	return err
}

// ended turns the cancellation of a quiet stream into an Unavailable error carrying its Silent.
func (w *watched) ended(err error) error {
	if silent, ok := errors.AsType[*Silent](context.Cause(w.attempt)); err != nil && ok {
		return connect.NewError(connect.CodeUnavailable, silent.Error()).WithCause(silent)
	}
	return err
}
