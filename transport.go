package icebath

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/kernel"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// ErrMoved is the cause of a stream that ended because its client moved to another server. The stream ends with the code Unavailable,
// and the program opens it again, which reaches the server the client uses now. A unary call the client sent before it moved finishes
// on the server it went to.
var ErrMoved = errors.New("This icebath client moved to another server, so the stream ended. Open it again to reach the server the " +
	"client uses now.")

// ErrClosed is the cause of a call made through a client that was closed, and of a call that was still running when it closed. The call
// fails with the code Unavailable.
var ErrClosed = errors.New("This icebath client was closed, so it makes no more calls.")

// Kinds of target.
const (
	// inProcess is a server that runs in this process
	inProcess = iota
	// attached is the server of a settings folder on this computer, reached through the folder's control channel with tickets
	attached
	// dialed is a server reached over the network with its password
	dialed
)

// target is one server a client reaches: the connection that carries the calls to it, what that connection keeps open, and the work
// the client runs on it. The client leaves a target for good once it moved to another one or closed.
type target struct {
	kind int
	// conn carries the calls, with the client's identity, waits and liveness probes
	conn *connect.Client
	// address is where the server is reached, without a password, and empty for a server in this process
	address string
	// link is the address a dialed server is reached at, with its password
	link string
	// identity is what the control channel of an attached server answered
	identity server.Identity
	// embedded is the server of an inProcess target
	embedded *kernel.Embedded
	// free closes what the connection keeps open, nil when it keeps nothing open
	free func()
	// life lasts while the client uses the target. It ends with ErrMoved when the client leaves it, which ends every stream open on it
	// and the work the client runs on it. shut lasts until the client closed, which also ends the unary calls still running
	life context.Context
	end  context.CancelCauseFunc
	shut context.Context
	quit context.CancelCauseFunc
	work sync.WaitGroup
	// gone is closed once the server of an attached target stopped hosting the settings folder, and goneOnce closes it
	gone     chan struct{}
	goneOnce sync.Once
	// calls counts the unary calls running on the target, which finish there when the client moves
	calls sync.WaitGroup
	// opening is held for reading while a stream opens and for writing while the client leaves the target, so no stream opens on a
	// target the client left. left is true once the client left it
	opening sync.RWMutex
	left    bool
	// mu guards answers, features, offered and rechecked
	mu sync.Mutex
	// answers ends the loops that answer the server's doctor and status asks on this target, nil while none run
	answers func()
	// features are what the server offered in the client's last hello on it
	features []string
	// offered is set once this computer is offered to the server, and rechecked once the client asks a saved server again from here
	offered, rechecked bool
}

// greeted keeps the features the server offered in a hello the client said on the target.
func (t *target) greeted(features []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.features = slices.Clone(features)
}

// offers reports whether the server offered feature in the client's last hello on the target.
func (t *target) offers(feature string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Contains(t.features, feature)
}

// newTarget returns a target of kind reached through conn, with free closing what conn keeps open.
func newTarget(kind int, conn *connect.Client, free func()) *target {
	life, end := context.WithCancelCause(context.Background())
	shut, quit := context.WithCancelCause(context.Background())
	return &target{kind: kind, conn: conn, free: free, life: life, end: end, shut: shut, quit: quit, gone: make(chan struct{})}
}

// hostLeft records that the server of the target stopped hosting the settings folder, so the work that holds the client there ends.
func (t *target) hostLeft() {
	t.goneOnce.Do(func() { close(t.gone) })
}

// run runs work on the target until the client leaves it.
func (t *target) run(work func(ctx context.Context)) {
	t.work.Go(func() { work(t.life) })
}

// answering replaces the loops that answer the server's asks on the target with the ones stop ends, nil for none.
func (t *target) answering(stop func()) {
	t.mu.Lock()
	before := t.answers
	t.answers = stop
	t.mu.Unlock()
	if before != nil {
		before()
	}
}

// once sets flag, a field of t, and reports whether it was not set before, so the work it stands for starts once per target.
func (t *target) once(flag *bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if *flag {
		return false
	}
	*flag = true
	return true
}

// depart ends the client's use of the target at once: no stream opens on it any more, and the streams open on it end with ErrMoved.
// closing ends the unary calls running on it too, and every stream with ErrClosed in place of ErrMoved, for a client that closes. It
// returns settle, which waits until the work the client runs on the target stopped and the unary calls running there finished, then
// closes what the connection keeps open.
func (t *target) depart(closing bool) (settle func()) {
	t.opening.Lock()
	t.left = true
	t.opening.Unlock()
	if closing {
		// The client closes rather than moves, which every call it ends says, so the closing cause stands before the streams end.
		t.quit(ErrClosed)
	}
	t.end(ErrMoved)
	return func() {
		t.answering(nil)
		t.work.Wait()
		t.calls.Wait()
		t.quit(nil)
		if t.free != nil {
			t.free()
		}
	}
}

// open opens a stream for spec on the target, or reports that the client left the target and opens nothing.
func (t *target) open(ctx context.Context, spec connect.Spec) (connect.ClientStream, bool, error) {
	t.opening.RLock()
	defer t.opening.RUnlock()
	if t.left {
		return nil, false, nil
	}
	life, end := context.WithCancelCause(ctx)
	s := &carried{target: t, caller: ctx, life: life, end: end, unary: spec.StreamType == connect.StreamTypeUnary}
	if s.unary {
		// A unary call finishes on the server it went to, also when the client moves meanwhile, since its outcome would be lost.
		t.calls.Add(1)
		s.stop = context.AfterFunc(t.shut, func() { end(ErrClosed) })
	} else {
		s.stop = context.AfterFunc(t.life, func() { end(ErrMoved) })
	}
	inner, err := t.conn.CallClientStream(life, spec)
	if err != nil {
		err = s.said(err)
		s.finish()
		return nil, true, err
	}
	s.inner = inner
	return s, true, nil
}

// switching is the transport of a client: it gives each new stream to the target the client uses at that moment, so the connection a
// program holds stays the same while the client moves between servers.
type switching struct {
	mu     sync.Mutex
	now    *target
	closed bool
}

// NewClientStream opens a stream for spec on the target the client uses at this moment, or refuses it with ErrClosed once the client
// closed.
func (s *switching) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	for {
		s.mu.Lock()
		t, closed := s.now, s.closed
		s.mu.Unlock()
		if closed || t == nil {
			return nil, connect.NewError(connect.CodeUnavailable, ErrClosed.Error()).WithCause(ErrClosed)
		}
		if stream, opened, err := t.open(ctx, spec); opened {
			return stream, err
		}
		// The client left t between the look and the open, and the next look finds the target it moved to.
	}
}

// swap gives every new stream to next from now on and returns the target it replaced, nil when there was none.
func (s *switching) swap(next *target) *target {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.now
	s.now = next
	return before
}

// current returns the target new streams go to, nil once the client closed.
func (s *switching) current() *target {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.now
}

// shut refuses every later stream and returns the target the client used last.
func (s *switching) shut() *target {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	last := s.now
	s.now = nil
	return last
}

// carried is a stream the switching transport opened on a target. A stream that is not unary ends with ErrMoved when the client leaves
// the target, every call ends with ErrClosed when the client closes, and the errors carry the public forms of the client's own causes.
type carried struct {
	target *target
	inner  connect.ClientStream
	unary  bool
	// caller is the context the program made the call with, and life the call's own, which ends when the client leaves the target or
	// closes
	caller context.Context
	life   context.Context
	end    context.CancelCauseFunc
	stop   func() bool
	once   sync.Once
}

// SendHeaders flushes the request headers of the inner stream.
func (c *carried) SendHeaders() error {
	return c.said(c.inner.SendHeaders())
}

// Send sends msg on the inner stream.
func (c *carried) Send(msg any) error {
	return c.said(c.inner.Send(msg))
}

// CloseSend closes the request side of the inner stream.
func (c *carried) CloseSend() error {
	return c.said(c.inner.CloseSend())
}

// Receive reads the next answer from the inner stream, and releases what the call keeps once the stream ended.
func (c *carried) Receive(msg any) error {
	err := c.inner.Receive(msg)
	if err == nil {
		return nil
	}
	err = c.said(err)
	c.finish()
	return err
}

// Close tears the inner stream down and releases what the call keeps.
func (c *carried) Close() error {
	err := c.said(c.inner.Close())
	c.finish()
	return err
}

// finish releases what the call keeps beside its inner stream, once.
func (c *carried) finish() {
	c.once.Do(func() {
		c.stop()
		c.end(nil)
		if c.unary {
			c.target.calls.Done()
		}
	})
}

// said returns err as the program sees it: Unavailable with ErrMoved or ErrClosed when the client left the target or closed while the
// call ran, and otherwise err with the public forms of a timed-out call, a silent stream and an unreachable server. A stream that is
// not unary and reads as ended (io.EOF) after the client left its target ended because the client left, since the server the client
// leaves ends its streams as part of the move, so it is told ErrMoved, or ErrClosed, as well. A unary call that ended keeps its end.
func (c *carried) said(err error) error {
	if err == nil {
		return nil
	}
	ended := errors.Is(err, io.EOF)
	if ended && c.unary {
		return err
	}
	if c.caller.Err() == nil {
		if cause := c.left(); cause != nil {
			return connect.NewError(connect.CodeUnavailable, cause.Error()).WithCause(cause)
		}
	}
	if ended {
		return err
	}
	return public(err, c.target)
}

// left returns why the call cannot go on: ErrClosed for any call once the client closed, ErrMoved for a stream once the client left the
// target for another, and nil while neither happened. It reads the target's state beside the call's own, which follows it a moment
// later.
func (c *carried) left() error {
	if errors.Is(context.Cause(c.life), ErrClosed) || errors.Is(context.Cause(c.target.shut), ErrClosed) {
		return ErrClosed
	}
	if !c.unary && (errors.Is(context.Cause(c.life), ErrMoved) || errors.Is(context.Cause(c.target.life), ErrMoved)) {
		return ErrMoved
	}
	return nil
}

// public returns err with the client mechanics' causes replaced by their public forms, so a program finds them with errors.As.
func public(err error, t *target) error {
	code, message := connect.CodeOf(err), err.Error()
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		message = failure.Message()
	}
	if timed, ok := errors.AsType[*client.TimedOut](err); ok {
		return connect.NewError(code, message).WithCause(&TimedOut{Procedure: timed.Procedure, Wait: timed.Wait, Changes: timed.Changes})
	}
	if silent, ok := errors.AsType[*client.Silent](err); ok {
		return connect.NewError(code, message).WithCause(&Silent{Procedure: silent.Procedure, Wait: silent.Wait})
	}
	if t != nil && t.kind == dialed {
		if unreached, ok := errors.AsType[*remote.Unreached](remote.Explain(err, t.link)); ok {
			said := unreachedOf(unreached)
			return connect.NewError(code, said.Error()).WithCause(said)
		}
	}
	return err
}
