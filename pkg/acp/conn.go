package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// DefaultLineLimit caps incoming line length (leaving room for embedded images); closingGrace bounds shutdown after EOF.
const (
	DefaultLineLimit = 50 << 20
	closingGrace     = 5 * time.Second
)

// Handler processes incoming JSON-RPC requests and notifications.
type Handler interface {
	// Request handles a request and returns a result, nil (serialized as {}), or an error. ctx is canceled on close or peer cancellation.
	Request(ctx context.Context, method string, params json.RawMessage) (any, error)
	// Notification handles a notification; calls are serialized in arrival order.
	Notification(ctx context.Context, method string, params json.RawMessage)
}

// Then wraps a request result with a callback invoked after the response is written.
type Then struct {
	Result any
	After  func()
}

// frame represents a JSON-RPC 2.0 request, notification, or response.
type frame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  *string         `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// answer stores the outcome of an outbound request.
type answer struct {
	result json.RawMessage
	err    error
}

// note queues a pending notification.
type note struct {
	method string
	params json.RawMessage
}

// Conn manages a bidirectional ACP JSON-RPC 2.0 stream.
type Conn struct {
	reader  io.Reader
	writer  io.Writer
	handler Handler
	limit   int

	// Serializes outbound writes.
	writing sync.Mutex

	mu sync.Mutex
	// Pending outbound requests keyed by ID.
	waiting map[int64]chan answer
	last    int64
	// Active inbound request cancellations keyed by raw JSON ID.
	serving map[string]context.CancelFunc
	// Queued inbound notifications and their condition variable.
	notes  []note
	wake   *sync.Cond
	closed bool
	// Error the calls made after the connection closed fail with: ErrClosed, or the *Panic that ended reading.
	cause error
	// Notification delivery counters for Settle.
	arrived, handed int64
	settled         *sync.Cond

	ctx    context.Context
	cancel context.CancelFunc
	// Tracks all background goroutines and active request handlers for graceful shutdown.
	work      sync.WaitGroup
	answering sync.WaitGroup
	done      chan struct{}
}

// NewConn constructs a Conn over reader and writer using handler. Call Serve to start reading.
func NewConn(reader io.Reader, writer io.Writer, handler Handler) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{reader: reader, writer: writer, handler: handler, limit: DefaultLineLimit, waiting: map[int64]chan answer{},
		serving: map[string]context.CancelFunc{}, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	c.wake = sync.NewCond(&c.mu)
	c.settled = sync.NewCond(&c.mu)
	return c
}

// Limit sets the maximum accepted line length before Serve is called.
func (c *Conn) Limit(longest int) *Conn {
	c.limit = longest
	return c
}

// Done returns a channel closed when Serve exits.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Serve reads from the stream until EOF, ctx cancellation, or Close, failing all pending calls on exit.
func (c *Conn) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, c.cancel)
	defer stop()
	c.work.Go(c.deliver)
	failed := make(chan error, 1)
	go func() { failed <- c.reading() }()
	var err error
	select {
	case err = <-failed:
		if err == nil {
			// Wait up to closingGrace for in-flight handlers and queued notifications after EOF.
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
	cause := ErrClosed
	if panicked, ok := errors.AsType[*Panic](err); ok {
		cause = panicked
	}
	c.end(cause)
	c.work.Wait()
	close(c.done)
	return err
}

// Close terminates the connection and fails pending requests; the caller owns the underlying stream.
func (c *Conn) Close() error {
	c.end(ErrClosed)
	return nil
}

// end closes the connection once, failing every waiting call with cause.
func (c *Conn) end(cause error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed, c.cause = true, cause
	waiting := c.waiting
	c.waiting = map[int64]chan answer{}
	c.wake.Broadcast()
	c.settled.Broadcast()
	c.mu.Unlock()
	c.cancel()
	for _, reply := range waiting {
		reply <- answer{err: cause}
	}
}

// reading runs read on Serve's reader goroutine. A panic while decoding a message ends reading with a *Panic, so the connection closes
// and its waiting calls fail instead of the process ending.
func (c *Conn) reading() (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = panicked("reading a message", p)
		}
	}()
	return c.read()
}

// panicked writes a recovered panic and its stack to the error log and returns it as a *Panic.
func panicked(doing string, p any) *Panic {
	log.Error().Str("doing", doing).Str("panic", fmt.Sprint(p)).Bytes("stack", debug.Stack()).
		Msg("Recovered a panic on an ACP connection")
	return &Panic{Value: p}
}

// Regexes to extract the id and method from oversized request lines, compiled on first use.
var (
	longID     = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`"id"\s*:\s*("(?:[^"\\]|\\.)*"|-?[0-9]+)`) })
	longMethod = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`"method"\s*:\s*"`) })
)

// read consumes newline-delimited frames from the reader until EOF or error.
func (c *Conn) read() error {
	lines := bufio.NewReaderSize(c.reader, 64<<10)
	ids, methods := longID(), longMethod()
	for {
		var line []byte
		over := false
		for {
			chunk, err := lines.ReadSlice('\n')
			if !over {
				if line = append(line, chunk...); c.limit > 0 && len(line) > c.limit+1 {
					// Drain the remainder of the oversized line and retain its prefix for error reporting.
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
			if id := ids.FindSubmatch(line); id != nil && methods.Match(line) {
				c.write(frame{ID: id[1], Error: &Error{Code: CodeInvalidRequest, Message: "Invalid request",
					Data: map[string]any{"details": (&TooLong{Limit: c.limit}).Error()}}})
			}
			continue
		}
		c.take(line)
	}
}

// take dispatches a parsed JSON-RPC frame.
func (c *Conn) take(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var got frame
	if err := json.Unmarshal(line, &got); err != nil {
		// Report JSON syntax errors with a null ID per JSON-RPC 2.0.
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

// requestKey normalizes a raw JSON-RPC request ID so answer and cancelled match identical logical IDs.
func requestKey(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return "s:" + s
		}
	}
	var num json.Number
	if json.Unmarshal(trimmed, &num) == nil && num != "" {
		if n, err := num.Int64(); err == nil {
			return "n:" + strconv.FormatInt(n, 10)
		}
		if f, err := num.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			if math.Trunc(f) == f && f >= -0x1p63 && f < 0x1p63 {
				return "n:" + strconv.FormatInt(int64(f), 10)
			}
			return "n:" + strconv.FormatFloat(f, 'g', -1, 64)
		}
	}
	return "n:" + string(trimmed)
}

// answer handles an inbound request concurrently.
func (c *Conn) answer(got frame) {
	key := requestKey(got.ID)
	ctx, cancel := context.WithCancel(context.WithValue(c.ctx, idKey{}, got.ID))
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		return
	}
	if _, exists := c.serving[key]; exists {
		c.mu.Unlock()
		cancel()
		c.write(frame{ID: got.ID, Error: &Error{Code: CodeInvalidRequest, Message: "Invalid request",
			Data: map[string]any{"details": "The request id is already in use by a request that has not finished."}}})
		return
	}
	c.serving[key] = cancel
	c.answering.Add(1)
	c.mu.Unlock()
	c.work.Go(func() {
		defer c.answering.Done()
		defer cancel()
		c.respond(ctx, key, got)
	})
}

// respond answers one inbound request. A panic while encoding the result or in its After step is written to the error log and, when no
// reply went out yet, answered as an internal error, so the peer is never left waiting and the process keeps running.
func (c *Conn) respond(ctx context.Context, key string, got frame) {
	replied := false
	release := func() {
		if replied {
			return
		}
		replied = true
		c.mu.Lock()
		delete(c.serving, key)
		c.mu.Unlock()
	}
	reply := func(message frame) {
		release()
		c.write(message)
	}
	defer func() {
		if p := recover(); p != nil {
			panicked("answering "+*got.Method, p)
			if !replied {
				reply(frame{ID: got.ID, Error: InternalError(fmt.Sprintf("handler panicked on %s: %v", *got.Method, p))})
			}
		}
		release()
	}()
	result, err := c.requested(ctx, *got.Method, got.Params)
	if err != nil {
		reply(frame{ID: got.ID, Error: failure(err)})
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
			reply(frame{ID: got.ID, Error: InternalError(err.Error())})
			return
		}
		if string(encoded) == "null" {
			encoded = json.RawMessage("{}")
		}
	}
	reply(frame{ID: got.ID, Result: encoded})
}

// idKey stores the inbound request ID in the handler context.
type idKey struct{}

// RequestID returns the raw JSON ID of the inbound request being handled, or nil outside a handler.
func RequestID(ctx context.Context) json.RawMessage {
	id, _ := ctx.Value(idKey{}).(json.RawMessage)
	return id
}

// requested invokes the request handler and converts panics into internal errors.
func (c *Conn) requested(ctx context.Context, method string, params json.RawMessage) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			panicked("answering "+method, p)
			result, err = nil, InternalError(fmt.Sprintf("handler panicked on %s: %v", method, p))
		}
	}()
	return c.handler.Request(ctx, method, params)
}

// notified invokes the notification handler, writing a panic there to the error log so delivery goes on with the next notification.
func (c *Conn) notified(method string, params json.RawMessage) {
	defer func() {
		if p := recover(); p != nil {
			panicked("handling "+method, p)
		}
	}()
	c.handler.Notification(c.ctx, method, params)
}

// cancelled aborts an in-flight inbound request when $/cancel_request arrives.
func (c *Conn) cancelled(params json.RawMessage) {
	var named struct {
		ID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &named) != nil || len(named.ID) == 0 {
		return
	}
	c.mu.Lock()
	cancel := c.serving[requestKey(named.ID)]
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// deliver dispatches queued notifications sequentially until the connection closes.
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

// Settle blocks until all notifications received so far have been processed, ctx expires, or the connection closes.
// Must not be called from within a Notification handler.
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

// encode marshals value to JSON without HTML escaping.
func encode(value any) (json.RawMessage, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

// write serializes and writes a single JSON-RPC frame line.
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

// parameters marshals params to JSON, defaulting to {} when nil.
func parameters(params any) (json.RawMessage, error) {
	if params == nil {
		return json.RawMessage("{}"), nil
	}
	return encode(params)
}

// Call sends a request and waits for its response into result, notifying the peer if ctx is canceled.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	sent, err := parameters(params)
	if err != nil {
		return err
	}
	reply := make(chan answer, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.cause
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

// Notify sends a one-way JSON-RPC notification.
func (c *Conn) Notify(method string, params any) error {
	sent, err := parameters(params)
	if err != nil {
		return err
	}
	return c.write(frame{Method: &method, Params: sent})
}
