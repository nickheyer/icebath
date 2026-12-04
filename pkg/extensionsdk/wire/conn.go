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

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Serves one request or notice of the other side, its body saying which. A nil message with no error answers with nothing
type Handler func(ctx context.Context, request *protocolv1.Frame) (proto.Message, error)

// Why a call found the stream ended without a failure of its own
var errEnded = errors.New("the connection ended")

// Key of the request of the other side a context serves
type servingKey struct{}

// Request of the other side a context serves: the connection it came over, none for a link with no Conn such as that of a module, its id
// there, which a request asked under the context names as its cause, and the context of the call of this side it was asked as part of
type serving struct {
	conn   *Conn
	id     int64
	caller context.Context
}

// Context serving the request of the other side with the id on a link with no Conn, such as that of a module, so a request asked under it
// names it as its cause
func Serving(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, servingKey{}, serving{id: id})
}

// Id of the request of the other side ctx serves on a link with no Conn, which a request asked under it names as its cause; 0 for none
func CauseOf(ctx context.Context) int64 {
	if s, ok := ctx.Value(servingKey{}).(serving); ok && s.conn == nil {
		return s.id
	}
	return 0
}

// Context of the call of this side the request served under ctx was asked as part of, as its cause names it. nil for a request asked on its
// own, or once that call ended
func Cause(ctx context.Context) context.Context {
	if s, ok := ctx.Value(servingKey{}).(serving); ok {
		return s.caller
	}
	return nil
}

// Connection over one stream of frames: requests sent and answered both ways at once, each request served on its own goroutine and the
// notices one after another in the order they came
type Conn struct {
	in      *bufio.Reader
	out     io.Writer
	handle  Handler
	writeMu sync.Mutex
	next    atomic.Int64
	mu      sync.Mutex
	// Replies waited for with the context of each call, the requests being served with what stops each, and the notices not yet served
	waiting map[int64]chan *protocolv1.Frame
	callers map[int64]context.Context
	serving map[int64]context.CancelFunc
	notices []*protocolv1.Frame
	noticed chan struct{}
	done    chan struct{}
	err     error
}

// Connection reading frames from in and writing them to out, serving the other side's requests with handle
func NewConn(in io.Reader, out io.Writer, handle Handler) *Conn {
	return &Conn{in: bufio.NewReaderSize(in, 1<<16), out: out, handle: handle, waiting: map[int64]chan *protocolv1.Frame{},
		callers: map[int64]context.Context{}, serving: map[int64]context.CancelFunc{}, noticed: make(chan struct{}, 1), done: make(chan struct{})}
}

// Reads frames until the stream ends, then stops what is being served and fails every call still waiting. It returns once the notices
// that came were served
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

// Closed once the stream ended
func (c *Conn) Done() <-chan struct{} { return c.done }

// Ends the connection, stopping what is served and failing what waits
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

// Hands a reply to the call waiting for it, stops the request a cancel names, queues a notice and serves a request on its own goroutine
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

// Serves the notices in the order they came until the stream ended and none is left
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

// Sends the reply of a request, its failure in its place when the answer is too large to send
func (c *Conn) reply(id int64, result proto.Message, err error) {
	if err := c.write(Reply(id, result, err)); errors.Is(err, ErrTooLarge) {
		c.write(Reply(id, nil, fmt.Errorf("the answer is too large: %w", err)))
	}
}

func (c *Conn) write(frame *protocolv1.Frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return Write(c.out, frame)
}

// Sends a request, its id assigned here, and waits for its reply, whose result is read into result unless it is nil. A request asked as
// ctx serves one of the other side names that one as its cause, and one whose context serves none names the one request of the other side
// served now while there is one alone. A reply of a failure returns an *Error, and a context that ends first tells the other side to stop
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

// Id of the one request of the other side served now, which a request asked with no context of one is taken to be asked as part of; 0
// while none or several are served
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

// Stops waiting for the reply of a call
func (c *Conn) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.waiting, id)
	delete(c.callers, id)
}

// Sends a notice, which is never answered
func (c *Conn) Notify(notice *protocolv1.Frame) error {
	notice.Id = 0
	return c.write(notice)
}

// Why a call found the stream ended
func (c *Conn) gone() error {
	if c.err != nil {
		return fmt.Errorf("%w: %w", errEnded, c.err)
	}
	return errEnded
}
