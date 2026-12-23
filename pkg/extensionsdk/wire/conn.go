package wire

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Handler processes an incoming request or notification frame.
type Handler func(ctx context.Context, request *protocolv1.Frame) (proto.Message, error)

var errEnded = errors.New("connection closed")

type servingKey struct{}

type serving struct {
	conn   *Conn
	id     int64
	caller context.Context
}

// Serving tags ctx with the remote request ID for links without a Conn (such as WASM modules).
func Serving(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, servingKey{}, serving{id: id})
}

// CauseOf returns the remote request ID associated with ctx on a non-Conn link, or 0 if none.
func CauseOf(ctx context.Context) int64 {
	if s, ok := ctx.Value(servingKey{}).(serving); ok && s.conn == nil {
		return s.id
	}
	return 0
}

// Cause returns the local caller context that triggered the request served under ctx, or nil.
func Cause(ctx context.Context) context.Context {
	if s, ok := ctx.Value(servingKey{}).(serving); ok {
		return s.caller
	}
	return nil
}

// Conn multiplexes bidirectional RPC requests and ordered notifications over a single stream.
type Conn struct {
	in      *bufio.Reader
	out     io.Writer
	handle  Handler
	writeMu sync.Mutex
	next    atomic.Int64
	mu      sync.Mutex
	waiting map[int64]chan *protocolv1.Frame
	callers map[int64]context.Context
	serving map[int64]context.CancelFunc
	notices []*protocolv1.Frame
	noticed chan struct{}
	done    chan struct{}
	err     error
}

// NewConn creates a Conn reading from in, writing to out, and dispatching requests to handle.
func NewConn(in io.Reader, out io.Writer, handle Handler) *Conn {
	return &Conn{in: bufio.NewReaderSize(in, 1<<16), out: out, handle: handle, waiting: map[int64]chan *protocolv1.Frame{},
		callers: map[int64]context.Context{}, serving: map[int64]context.CancelFunc{}, noticed: make(chan struct{}, 1), done: make(chan struct{})}
}

// Run reads frames until EOF or error, cancels active handlers, fails pending calls, and drains queued notices.
func (c *Conn) Run(ctx context.Context) error {
	notices := make(chan struct{})
	go func() {
		defer close(notices)
		c.serveNotices(ctx)
	}()
	var err error
	for {
		frame := &protocolv1.Frame{}
		if err = Read(c.in, frame); err != nil {
			break
		}
		c.route(ctx, frame)
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	c.close(err)
	<-notices
	return err
}

// Done returns a channel closed when the stream terminates.
func (c *Conn) Done() <-chan struct{} { return c.done }

func (c *Conn) close(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.done:
		return
	default:
	}
	c.err = err
	close(c.done)
	for id, reply := range c.waiting {
		close(reply)
		delete(c.waiting, id)
	}
	clear(c.callers)
	for id, cancel := range c.serving {
		cancel()
		delete(c.serving, id)
	}
}

func (c *Conn) route(ctx context.Context, frame *protocolv1.Frame) {
	id := frame.GetId()
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_Reply:
		c.mu.Lock()
		reply := c.waiting[id]
		delete(c.waiting, id)
		delete(c.callers, id)
		c.mu.Unlock()
		if reply != nil {
			reply <- frame
		}
		return
	case *protocolv1.Frame_Cancel:
		c.mu.Lock()
		cancel := c.serving[body.Cancel.GetId()]
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	if id == 0 {
		c.mu.Lock()
		c.notices = append(c.notices, frame)
		c.mu.Unlock()
		select {
		case c.noticed <- struct{}{}:
		default:
		}
		return
	}
	serve, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		cancel()
		return
	default:
	}
	if _, exists := c.serving[id]; exists {
		c.mu.Unlock()
		cancel()
		c.reply(id, nil, errors.New("duplicate in-flight frame id"))
		return
	}
	c.serving[id] = cancel
	caller := c.callers[frame.GetCause()]
	c.mu.Unlock()
	serve = context.WithValue(serve, servingKey{}, serving{conn: c, id: id, caller: caller})
	go func() {
		defer cancel()
		result, err := c.handle(serve, frame)
		c.mu.Lock()
		delete(c.serving, id)
		c.mu.Unlock()
		c.reply(id, result, err)
	}()
}

func (c *Conn) serveNotices(ctx context.Context) {
	for {
		c.mu.Lock()
		var notice *protocolv1.Frame
		if len(c.notices) > 0 {
			notice = c.notices[0]
			c.notices = c.notices[1:]
		}
		c.mu.Unlock()
		if notice != nil {
			c.handle(ctx, notice)
			continue
		}
		select {
		case <-c.noticed:
		case <-c.done:
			c.mu.Lock()
			left := len(c.notices)
			c.mu.Unlock()
			if left == 0 {
				return
			}
		}
	}
}

func (c *Conn) reply(id int64, result proto.Message, err error) {
	if err := c.write(Reply(id, result, err)); errors.Is(err, ErrTooLarge) {
		c.write(Reply(id, nil, fmt.Errorf("reply too large: %w", err)))
	}
}

func (c *Conn) write(frame *protocolv1.Frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return Write(c.out, frame)
}

// Call sends request and waits for its reply, unmarshaling the result if non-nil.
// It propagates the active serving cause and sends a cancel frame if ctx expires first.
func (c *Conn) Call(ctx context.Context, request *protocolv1.Frame, result proto.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := c.next.Add(1)
	request.Id = id
	if s, ok := ctx.Value(servingKey{}).(serving); ok && s.conn == c {
		request.Cause = s.id
	} else {
		request.Cause = c.sole()
	}
	reply := make(chan *protocolv1.Frame, 1)
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return c.gone()
	default:
	}
	c.waiting[id], c.callers[id] = reply, ctx
	c.mu.Unlock()
	if err := c.write(request); err != nil {
		c.forget(id)
		return err
	}
	select {
	case frame, ok := <-reply:
		if !ok {
			return c.gone()
		}
		return Answer(frame.GetReply(), result)
	case <-ctx.Done():
		c.forget(id)
		c.Notify(&protocolv1.Frame{Body: &protocolv1.Frame_Cancel{Cancel: &protocolv1.Cancel{Id: id}}})
		return ctx.Err()
	}
}

func (c *Conn) sole() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.serving) != 1 {
		return 0
	}
	for id := range c.serving {
		return id
	}
	return 0
}

func (c *Conn) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.waiting, id)
	delete(c.callers, id)
}

// Notify sends a one-way notification frame with ID 0.
func (c *Conn) Notify(notice *protocolv1.Frame) error {
	notice.Id = 0
	return c.write(notice)
}

func (c *Conn) gone() error {
	if c.err != nil {
		return fmt.Errorf("%w: %w", errEnded, c.err)
	}
	return errEnded
}
