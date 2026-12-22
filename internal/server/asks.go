package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
)

// ErrNoClient is returned by Asks.Ask when the target window has no active stream or disconnects before answering.
var ErrNoClient = errors.New("client does not accept server requests")

// Asks coordinates server-initiated requests (Q) and responses (A) with the client programs of connected windows. Each window
// registers a stream via Open, server handlers send requests and wait via Ask, and the client delivers responses via Answer. The zero
// value is ready to use.
type Asks[Q, A any] struct {
	mu      sync.Mutex
	streams map[string]*asksStream[Q]
	waiting map[string]*asksWait[A]
	// opened closes when the next stream opens, so a caller in Await looks again. Nil while nobody waits.
	opened chan struct{}
}

// asksStream holds the active request channel for a single window.
type asksStream[Q any] struct {
	asks chan Q
	// gone closes when the stream ends or is superseded by a newer stream for the same window.
	gone chan struct{}
}

// asksWait tracks one in-flight request waiting for a response.
type asksWait[A any] struct {
	window string
	answer chan A
}

// Open registers an ask stream for window and returns the outbound channel, a gone signal closed
// if superseded, and a cleanup function that must be called when the stream exits.
func (a *Asks[Q, A]) Open(window string) (asks <-chan Q, gone <-chan struct{}, done func()) {
	stream := &asksStream[Q]{asks: make(chan Q), gone: make(chan struct{})}
	a.mu.Lock()
	if a.streams == nil {
		a.streams = map[string]*asksStream[Q]{}
	}
	if old := a.streams[window]; old != nil {
		close(old.gone)
	}
	a.streams[window] = stream
	if a.opened != nil {
		close(a.opened)
		a.opened = nil
	}
	a.mu.Unlock()
	return stream.asks, stream.gone, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.streams[window] == stream {
			delete(a.streams, window)
			close(stream.gone)
		}
	}
}

// Listening reports whether window has an open ask stream.
func (a *Asks[Q, A]) Listening(window string) bool {
	if window == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.streams[window] != nil
}

// Await blocks until window has an open ask stream or ctx ends, and returns ErrNoClient for a caller that names no window.
func (a *Asks[Q, A]) Await(ctx context.Context, window string) error {
	if window == "" {
		return ErrNoClient
	}
	for {
		a.mu.Lock()
		if a.streams[window] != nil {
			a.mu.Unlock()
			return nil
		}
		if a.opened == nil {
			a.opened = make(chan struct{})
		}
		opened := a.opened
		a.mu.Unlock()
		select {
		case <-opened:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// Ask sends a newly allocated request to window and waits for its response. If ctx is cancelled
// first, Ask sends a cancellation message built by ended and returns the context error. It returns
// ErrNoClient if window has no open stream or disconnects before responding.
func (a *Asks[Q, A]) Ask(ctx context.Context, window string, ask, ended func(id string) Q) (A, error) {
	var none A
	a.mu.Lock()
	stream := a.streams[window]
	if window == "" || stream == nil {
		a.mu.Unlock()
		return none, ErrNoClient
	}
	raw := make([]byte, 16)
	rand.Read(raw)
	id := hex.EncodeToString(raw)
	wait := &asksWait[A]{window: window, answer: make(chan A, 1)}
	if a.waiting == nil {
		a.waiting = map[string]*asksWait[A]{}
	}
	a.waiting[id] = wait
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.waiting, id)
		a.mu.Unlock()
	}()
	select {
	case stream.asks <- ask(id):
	case <-stream.gone:
		return none, ErrNoClient
	case <-ctx.Done():
		return none, context.Cause(ctx)
	}
	select {
	case answer := <-wait.answer:
		return answer, nil
	case <-stream.gone:
		return none, ErrNoClient
	case <-ctx.Done():
		// Send cancellation asynchronously so caller cancellation returns immediately.
		go func() {
			select {
			case stream.asks <- ended(id):
			case <-stream.gone:
			}
		}()
		return none, context.Cause(ctx)
	}
}

// Answer delivers the response the client of window sent for request id and returns true if the request is unknown, already
// completed, or belonged to a different window.
func (a *Asks[Q, A]) Answer(window, id string, answer A) (gone bool) {
	a.mu.Lock()
	wait := a.waiting[id]
	if wait == nil || wait.window != window || window == "" {
		a.mu.Unlock()
		return true
	}
	delete(a.waiting, id)
	a.mu.Unlock()
	wait.answer <- answer
	return false
}
