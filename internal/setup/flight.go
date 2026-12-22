package setup

import (
	"context"
	"fmt"
	"sync"

	"github.com/rs/zerolog/log"
)

// flight runs at most one call per key at a time. Callers that overlap a running call share its result, and a finished result is never
// kept, so the next caller runs afresh. Clients poll setup from several places at once, and without this one slow check (a blocked
// keyring, a token refresh) would run once per overlapping poll, every run resolving the same state and racing the same refresh.
type flight[T any] struct {
	mu    sync.Mutex
	calls map[string]*flightCall[T]
}

// flightCall is one running call that overlapping callers wait on.
type flightCall[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// do runs fn for key, or joins the run already going for key. The run gets a context the callers' cancellation does not reach, so a
// joiner is not cut off when the first caller's client leaves, but life (the server lifetime) still stops it. A caller whose ctx ends
// first gets ctx.Err() while the run finishes for the others. The run starts through spawn, which counts it for the setup's Close, and a
// setup that closed runs nothing and answers errClosed.
func (f *flight[T]) do(ctx, life context.Context, spawn func(func()) bool, key string, fn func(context.Context) (T, error)) (T, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]*flightCall[T]{}
	}
	c, joined := f.calls[key]
	if !joined {
		c = &flightCall[T]{done: make(chan struct{})}
		run, cancel := context.WithCancel(context.WithoutCancel(ctx))
		stop := context.AfterFunc(life, cancel)
		if !spawn(func() {
			defer cancel()
			defer stop()
			f.run(run, key, c, fn)
		}) {
			f.mu.Unlock()
			stop()
			cancel()
			var zero T
			return zero, errClosed
		}
		f.calls[key] = c
	}
	f.mu.Unlock()
	select {
	case <-c.done:
		return c.value, c.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// run executes fn, publishes its result to every waiter, and forgets the call before waking them.
func (f *flight[T]) run(ctx context.Context, key string, c *flightCall[T], fn func(context.Context) (T, error)) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Any("panic", r).Str("call", key).Msg("Setup check panicked")
			c.err = fmt.Errorf("The setup check stopped unexpectedly: %v.", r)
		}
		f.mu.Lock()
		delete(f.calls, key)
		f.mu.Unlock()
		close(c.done)
	}()
	c.value, c.err = fn(ctx)
}
