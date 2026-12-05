package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Longest line a connection reads unless it is told another, which leaves room for the pictures a prompt may carry, and how long
// the requests being answered are given to finish once the other end wrote its last
const (
	DefaultLineLimit = 50 << 20
	closingGrace     = 5 * time.Second
)

// What answers the other end of a connection
type Handler interface {
	// Answers a request with what is sent back, an empty object for nothing, or with the failure it is refused with. The context ends
	// once the connection does, or once the other end says it no longer waits for the answer
	Request(ctx context.Context, method string, params json.RawMessage) (any, error)
	// Takes a notification. Notifications are handed over one at a time, in the order they arrived
	Notification(ctx context.Context, method string, params json.RawMessage)
}

// An answer with something to do once it was written, such as telling the other end what it could not be told before it knew the
// answer
type Then struct {
	Result any
	After  func()
}

// One message as it travels: a request with an id and a method, a notification with a method alone, or the answer to a request
type frame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  *string         `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// The answer to a request this end made
type answer struct {
	result json.RawMessage
	err    error
}

// A notification that waits its turn
type note struct {
	method string
	params json.RawMessage
}

// One end of a conversation in the protocol over a stream: it answers what the other end asks through its handler, and asks the other
// end in turn
type Conn struct {
	reader  io.Reader
	writer  io.Writer
	handler Handler
	limit   int

	// One message is written at a time
	writing sync.Mutex

	mu sync.Mutex
	// Requests this end made that wait for their answers, by id, and the id of the last one
	waiting map[int64]chan answer
	last    int64
	// Requests of the other end being answered, by id as it wrote it, each with what stops its answer
	serving map[string]context.CancelFunc
	// Notifications that wait their turn, and what wakes whoever hands them over
	notes  []note
	wake   *sync.Cond
	closed bool
	// How many notifications arrived and how many of them were handed over, and what wakes whoever waits for the two to meet
	arrived, handed int64
	settled         *sync.Cond

	ctx    context.Context
	cancel context.CancelFunc
	// Requests being answered and the handing over of notifications, which the end of the connection waits for, and the requests
	// alone, which a stream that ended is kept open for a while
	work      sync.WaitGroup
	answering sync.WaitGroup
	done      chan struct{}
}

// A connection that reads the other end from the reader and writes to it through the writer, answering through the handler. Nothing is
// read until it is served
func NewConn(reader io.Reader, writer io.Writer, handler Handler) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{reader: reader, writer: writer, handler: handler, limit: DefaultLineLimit, waiting: map[int64]chan answer{},
		serving: map[string]context.CancelFunc{}, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	c.wake = sync.NewCond(&c.mu)
	c.settled = sync.NewCond(&c.mu)
	return c
}

// Sets the longest line the connection reads, before it is served
func (c *Conn) Limit(longest int) *Conn {
	c.limit = longest
	return c
}

// Closed once the connection was served to its end, with everything it was answering over
func (c *Conn) Done() <-chan struct{} { return c.done }

// Reads the other end until its stream ends, the context is done or the connection is closed, answering what it asks. It returns nil
// for a stream that ended, and what went wrong otherwise. Every request still waiting for its answer fails once it returns
func (c *Conn) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, c.cancel)
	defer stop()
	c.work.Go(c.deliver)
	failed := make(chan error, 1)
	go func() { failed <- c.read() }()
	var err error
	select {
	case err = <-failed:
		if err == nil {
			// The other end wrote its last: what it asked before is still answered, as it may read on, and what it told before is
			// still handed over
			answered := make(chan struct{})
			go func() {
				c.answering.Wait()
				c.Settle(c.ctx)
				close(answered)
			}()
			select {
			case <-answered:
			case <-time.After(closingGrace):
			case <-c.ctx.Done():
			}
		}
	case <-c.ctx.Done():
		err = ctx.Err()
	}
	c.end()
	c.work.Wait()
	close(c.done)
	return err
}

// Ends the connection: what is being answered is stopped, and whatever waits for an answer fails. The stream is the caller's to close
func (c *Conn) Close() error {
	c.end()
	return nil
}

func (c *Conn) end() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	waiting := c.waiting
	c.waiting = map[int64]chan answer{}
	c.wake.Broadcast()
	c.settled.Broadcast()
	c.mu.Unlock()
	c.cancel()
	for _, reply := range waiting {
		reply <- answer{err: ErrClosed}
	}
}

// What the start of a line too long to read tells of the message it holds: its id, and that it names a method
var (
	longID     = regexp.MustCompile(`"id"\s*:\s*("(?:[^"\\]|\\.)*"|-?[0-9]+)`)
	longMethod = regexp.MustCompile(`"method"\s*:\s*"`)
)

// Reads the lines of the other end, each a message, until the stream ends
func (c *Conn) read() error {
	lines := bufio.NewReaderSize(c.reader, 64<<10)
	for {
		var line []byte
		over := false
		for {
			chunk, err := lines.ReadSlice('\n')
			if !over {
				if line = append(line, chunk...); c.limit > 0 && len(line) > c.limit+1 {
					// The rest of the line is read past, and its start says whom to tell
					over, line = true, bytes.Clone(line[:min(len(line), 4<<10)])
				}
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if err != nil {
				if errors.Is(err, io.EOF) && !over && len(bytes.TrimSpace(line)) > 0 {
					c.take(line)
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
				select {
				case <-c.ctx.Done():
					return nil
				default:
					return err
				}
			}
			break
		}
		if over {
			if id := longID.FindSubmatch(line); id != nil && longMethod.Match(line) {
				c.write(frame{ID: id[1], Error: &Error{Code: CodeInvalidRequest, Message: "Invalid request",
					Data: map[string]any{"details": (&TooLong{Limit: c.limit}).Error()}}})
			}
			continue
		}
		c.take(line)
	}
}

// Takes one message: a request is answered on its own, a notification waits its turn, and an answer goes to whoever asked
func (c *Conn) take(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var got frame
	if err := json.Unmarshal(line, &got); err != nil {
		// What can't be read is told as the protocol says, to no request in particular
		c.write(frame{ID: json.RawMessage("null"), Error: &Error{Code: CodeParseError, Message: "Parse error",
			Data: map[string]any{"details": err.Error()}}})
		return
	}
	named := len(got.ID) > 0 && string(got.ID) != "null"
	switch {
	case got.Method != nil && named:
		c.answer(got)
	case got.Method != nil:
		if *got.Method == MethodCancelRequest {
			c.cancelled(got.Params)
			return
		}
		c.mu.Lock()
		if !c.closed {
			c.notes = append(c.notes, note{*got.Method, got.Params})
			c.arrived++
			c.wake.Signal()
		}
		c.mu.Unlock()
	case named:
		id, err := strconv.ParseInt(string(got.ID), 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		reply, asked := c.waiting[id]
		delete(c.waiting, id)
		c.mu.Unlock()
		if !asked {
			return
		}
		if got.Error != nil {
			reply <- answer{err: got.Error}
			return
		}
		reply <- answer{result: got.Result}
	}
}

// Answers a request of the other end on its own, so one that takes long holds no other up
func (c *Conn) answer(got frame) {
	key := string(got.ID)
	ctx, cancel := context.WithCancel(context.WithValue(c.ctx, idKey{}, got.ID))
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		return
	}
	c.serving[key] = cancel
	c.answering.Add(1)
	c.mu.Unlock()
	c.work.Go(func() {
		defer c.answering.Done()
		defer func() {
			c.mu.Lock()
			delete(c.serving, key)
			c.mu.Unlock()
			cancel()
		}()
		result, err := c.requested(ctx, *got.Method, got.Params)
		if err != nil {
			c.write(frame{ID: got.ID, Error: failure(err)})
			return
		}
		if then, ok := result.(Then); ok {
			result = then.Result
			if then.After != nil {
				defer then.After()
			}
		}
		encoded := json.RawMessage("{}")
		if result != nil {
			if encoded, err = encode(result); err != nil {
				c.write(frame{ID: got.ID, Error: InternalError(err.Error())})
				return
			}
			if string(encoded) == "null" {
				encoded = json.RawMessage("{}")
			}
		}
		c.write(frame{ID: got.ID, Result: encoded})
	})
}

// Key of the id of the request a handler answers, in the context it is handed
type idKey struct{}

// Id the other end gave the request a handler answers, as it wrote it. Empty outside the answer to a request
func RequestID(ctx context.Context) json.RawMessage {
	id, _ := ctx.Value(idKey{}).(json.RawMessage)
	return id
}

// requested returns the handler's answer to a request. A panic in the handler becomes the request's refusal error, so one request that
// breaks does not end any other requests.
func (c *Conn) requested(ctx context.Context, method string, params json.RawMessage) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			result, err = nil, InternalError(fmt.Sprintf("Answering %s broke: %v.", method, p))
		}
	}()
	return c.handler.Request(ctx, method, params)
}

// Hands one notification to the handler, a panic of the handler dropping the notification alone
func (c *Conn) notified(method string, params json.RawMessage) {
	defer func() { recover() }()
	c.handler.Notification(c.ctx, method, params)
}

// Stops the answer to the request the other end says it no longer waits for
func (c *Conn) cancelled(params json.RawMessage) {
	var named struct {
		ID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &named) != nil || len(named.ID) == 0 {
		return
	}
	c.mu.Lock()
	cancel := c.serving[string(bytes.TrimSpace(named.ID))]
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Hands the notifications over one at a time, in the order they arrived, until the connection ends
func (c *Conn) deliver() {
	for {
		c.mu.Lock()
		for len(c.notes) == 0 && !c.closed {
			c.wake.Wait()
		}
		if c.closed {
			c.mu.Unlock()
			return
		}
		next := c.notes[0]
		c.notes = c.notes[1:]
		c.mu.Unlock()
		c.notified(next.method, next.params)
		c.mu.Lock()
		c.handed++
		c.settled.Broadcast()
		c.mu.Unlock()
	}
}

// Waits until every notification that had arrived by now was handed over. An answer is read as soon as it arrives, ahead of the
// notifications that came before it and still wait their turn, so whoever acts on an answer by what the other end told before it
// settles first. It returns early with the failure of a context that is done, and at once for a connection that ended. Never called
// from a handler of notifications, which would wait for itself
func (c *Conn) Settle(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		c.settled.Broadcast()
		c.mu.Unlock()
	})
	defer stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	for target := c.arrived; c.handed < target && !c.closed && ctx.Err() == nil; {
		c.settled.Wait()
	}
	return ctx.Err()
}

// The value as JSON, with the marks of a web page written as they are
func encode(value any) (json.RawMessage, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

// Writes one message on a line of its own
func (c *Conn) write(message frame) error {
	message.Version = "2.0"
	line, err := encode(message)
	if err != nil {
		return err
	}
	c.writing.Lock()
	defer c.writing.Unlock()
	select {
	case <-c.ctx.Done():
		return ErrClosed
	default:
	}
	_, err = c.writer.Write(append(line, '\n'))
	return err
}

// The parameters of a message as JSON, an empty object for none
func parameters(params any) (json.RawMessage, error) {
	if params == nil {
		return json.RawMessage("{}"), nil
	}
	return encode(params)
}

// Asks the other end and waits for its answer, which is read into result unless that is nil. A failure the other end answers with is
// an *Error. The request is given up once the context is done, which the other end is told
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	sent, err := parameters(params)
	if err != nil {
		return err
	}
	reply := make(chan answer, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.last++
	id := c.last
	c.waiting[id] = reply
	c.mu.Unlock()
	named := json.RawMessage(strconv.FormatInt(id, 10))
	if err := c.write(frame{ID: named, Method: &method, Params: sent}); err != nil {
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
		return err
	}
	select {
	case got := <-reply:
		if got.err != nil {
			return got.err
		}
		if result == nil || len(got.result) == 0 {
			return nil
		}
		return json.Unmarshal(got.result, result)
	case <-ctx.Done():
		c.mu.Lock()
		_, still := c.waiting[id]
		delete(c.waiting, id)
		c.mu.Unlock()
		if still {
			cancel := MethodCancelRequest
			told, _ := encode(map[string]any{"requestId": id})
			c.write(frame{Method: &cancel, Params: told})
		}
		return ctx.Err()
	}
}

// Tells the other end something it sends no answer to
func (c *Conn) Notify(method string, params any) error {
	sent, err := parameters(params)
	if err != nil {
		return err
	}
	return c.write(frame{Method: &method, Params: sent})
}
