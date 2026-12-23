package bridge

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	devicev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// Refusal codes a client answers with.
const (
	// Execution is off, or the grant is missing, expired or unknown to the client.
	codeDenied = int32(devicev1.Refusal_REFUSAL_DENIED)
)

// RequestError is a request the client refused or could not run. Code is the client's refusal, or 0 when nothing answered.
type RequestError struct {
	Code    int32
	Message string
}

func (e *RequestError) Error() string { return e.Message }

// errNotConnected is a request with no window to carry it.
var errNotConnected = &RequestError{Message: "the user's app is not connected"}

// Asks a stream holds before a sender waits for room.
const outgoing = 64

// How long withdrawing an ask may wait for room on the stream.
const withdrawWait = 5 * time.Second

// Serving is one open Serve stream: the window it belongs to, the device it serves, and the asks waiting for answers.
type Serving struct {
	window string
	device string
	// Context of the stream's request, which carries the connection's grant.
	ctx context.Context
	// Messages for the client, sent in order by the stream's handler.
	out  chan *devicev1.ServeResponse
	done chan struct{}
	once sync.Once

	mu    sync.Mutex
	next  uint64
	waits map[uint64]chan *devicev1.Answer
}

// Serve makes a stream of window the carrier of its device's requests and returns it. A stream the window had open before is closed.
func (b *Bridge) Serve(ctx context.Context, window, device string) *Serving {
	s := &Serving{window: window, device: device, ctx: ctx, out: make(chan *devicev1.ServeResponse, outgoing), done: make(chan struct{}),
		waits: map[uint64]chan *devicev1.Answer{}}
	b.mu.Lock()
	c := b.clientLocked(window)
	old := c.serving
	c.serving = s
	b.mu.Unlock()
	if old != nil {
		old.close()
	}
	return s
}

// Unserve ends s: every ask still waiting fails at once.
func (b *Bridge) Unserve(s *Serving) {
	b.mu.Lock()
	if c := b.clients[s.window]; c != nil && c.serving == s {
		c.serving = nil
		b.tidyLocked(s.window)
	}
	b.rebindRoutesFromLocked(s.window)
	b.mu.Unlock()
	s.close()
}

// Out returns the messages the stream's handler sends to the client.
func (s *Serving) Out() <-chan *devicev1.ServeResponse { return s.out }

// Done is closed when the stream stops carrying requests, as when the window opened another.
func (s *Serving) Done() <-chan struct{} { return s.done }

func (s *Serving) close() {
	s.once.Do(func() { close(s.done) })
}

// closing reports whether the stream stopped carrying requests.
func (s *Serving) closing() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// Answer hands the client's answer to the ask waiting for it. An answer nobody waits for any more is dropped.
func (s *Serving) Answer(answer *devicev1.Answer) {
	s.mu.Lock()
	reply := s.waits[answer.GetId()]
	delete(s.waits, answer.GetId())
	s.mu.Unlock()
	if reply != nil {
		reply <- answer
	}
}

// ask sends one ask and waits up to wait for its answer.
func (s *Serving) ask(ctx context.Context, ask *devicev1.Ask, wait time.Duration) (*devicev1.Answer, *RequestError) {
	reply := make(chan *devicev1.Answer, 1)
	s.mu.Lock()
	s.next++
	id := s.next
	ask.Id = id
	s.waits[id] = reply
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waits, id)
		s.mu.Unlock()
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case s.out <- &devicev1.ServeResponse{Kind: &devicev1.ServeResponse_Ask{Ask: ask}}:
	case <-s.done:
		return nil, errNotConnected
	case <-ctx.Done():
		return nil, &RequestError{Message: "the call was stopped before the user's app was asked"}
	case <-timer.C:
		return nil, &RequestError{Message: "the user's app did not take the request in time"}
	}
	select {
	case answer := <-reply:
		if failed := answer.GetFailed(); failed != nil {
			return nil, &RequestError{Code: int32(failed.GetCode()), Message: told(failed.GetMessage(), reasonMost)}
		}
		return answer, nil
	case <-s.done:
		return nil, &RequestError{Message: "the user's app disconnected before it answered"}
	case <-ctx.Done():
		s.withdraw(id, "cancelled")
		return nil, &RequestError{Message: "the call was stopped"}
	case <-timer.C:
		s.withdraw(id, "timeout")
		return nil, &RequestError{Message: "the user's app did not answer in time"}
	}
}

// withdraw tells the client the server stopped waiting for ask id, so it takes down any consent prompt it shows.
func (s *Serving) withdraw(id uint64, reason string) {
	timer := time.NewTimer(withdrawWait)
	defer timer.Stop()
	select {
	case s.out <- &devicev1.ServeResponse{Kind: &devicev1.ServeResponse_Withdrawn{Withdrawn: &devicev1.Withdrawn{Id: id, Reason: reason}}}:
	case <-s.done:
	case <-timer.C:
	}
}

// clip returns text cut to at most limit characters.
func clip(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

// told returns a short text the client sent, such as a refusal or a reason, cut to limit characters on one line with no terminal
// escapes or control characters, so it can go into a tool result, a log or a consent prompt unchanged.
func told(text string, limit int) string {
	text = strings.Join(strings.Fields(safetext.SanitizeDisplay(clip(text, limit))), " ")
	return clip(text, limit)
}
