package speech

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/rs/zerolog/log"
)

// Flights runs one load per key at a time on behalf of every caller that asks for that key. Its owner guards it with the mutex that
// guards what the loads produce, so finding nothing loaded and joining or beginning a load is one step under that mutex.
//
// A load runs on a goroutine and under a context of its own, so one caller's context ending never fails the load for the others
// waiting on it: that caller leaves at once, and the load is canceled only when no caller is left waiting for it. A load that still
// ends well lands like any other, for the next caller to find.
type Flights[V, L any] struct {
	flying map[string]*flight[L]
}

// flight is one load in progress, shared by the caller that began it and every caller that asked for the same key since.
type flight[L any] struct {
	// done closes once the load ended and the fields below hold how.
	done chan struct{}
	// lease is what landing the load handed the caller that began it, set while leased is.
	lease  L
	leased bool
	err    error
	// panicked holds what the loader panicked with, for the caller that began the load to raise again.
	panicked any
	// leader is set while the caller that began the load still waits for it, and waiters counts the other callers waiting.
	leader  bool
	waiters int
	// abandoned is set once every caller left and the load was canceled for it.
	abandoned bool
	// cancel ends the context the loader runs under.
	cancel context.CancelFunc
}

// leave takes a caller that stops waiting out of the flight, and cancels the load once no caller is left waiting for it. The owner's
// mutex is held. Leaving a load that already ended changes nothing: its context is over.
func (f *flight[L]) leave(leader bool) {
	if leader {
		f.leader = false
	} else {
		f.waiters--
	}
	if !f.leader && f.waiters == 0 {
		f.abandoned = true
		f.cancel()
	}
}

// Landing is how the owner of a Flights takes what a load returned.
type Landing[V, L any] struct {
	// Land keeps a loaded value. It runs with the owner's mutex held, and returns the lease of the caller that began the load when
	// leased is set, and the work left to do once the mutex is released, nil for none.
	Land func(value V, leased bool) (lease L, after func())
	// Drop gives back a lease whose caller left before taking it. It runs with the owner's mutex released.
	Drop func(lease L)
}

// Load joins the load in flight for key, or begins one with load when there is none. The caller holds mu, and Load returns with mu
// released. joined reports that the caller waited on a load another caller began: when err is nil that load ended well, or ended with
// the context of a caller that gave up on it, and the caller looks again for what it asked for. Otherwise the caller began the load
// itself, and lease is what Land leased it. A loader that panics or ends its goroutine fails the load for every caller that joined it,
// and the caller that began it panics with the loader's own value.
func (f *Flights[V, L]) Load(ctx context.Context, mu *sync.Mutex, key string, load func(context.Context) (V, error),
	landing Landing[V, L]) (lease L, joined bool, err error) {
	var none L
	if wait := f.flying[key]; wait != nil {
		wait.waiters++
		mu.Unlock()
		select {
		case <-wait.done:
			mu.Lock()
			wait.waiters--
			err := wait.err
			mu.Unlock()
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				return none, true, err
			}
			return none, true, nil
		case <-ctx.Done():
			mu.Lock()
			wait.leave(false)
			mu.Unlock()
			return none, true, ctx.Err()
		}
	}
	if f.flying == nil {
		f.flying = map[string]*flight[L]{}
	}
	loadCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	began := &flight[L]{done: make(chan struct{}), leader: true, cancel: cancel}
	f.flying[key] = began
	mu.Unlock()

	go f.run(loadCtx, mu, key, began, load, landing.Land)

	select {
	case <-began.done:
	case <-ctx.Done():
	}
	mu.Lock()
	lease, leased, err, panicked := began.lease, began.leased, began.err, began.panicked
	began.lease, began.leased = none, false
	began.leave(true)
	mu.Unlock()
	if panicked != nil {
		panic(panicked)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if leased {
			landing.Drop(lease)
		}
		return none, false, err
	}
	return lease, false, nil
}

// run runs load for began and settles the flight with what it returned. A value lands through land, leased to the caller that began
// the load when that caller still waits. A loader that panics or ends its goroutine settles the flight with an error, so no caller
// waits on it forever, and a panic is handed to the caller that began the load to raise again. The error of a load every caller left
// reads as a canceled context whatever the loader returned once its context ended, so a caller that joined after is not failed by a
// cancellation it never asked for, and loads again.
func (f *Flights[V, L]) run(ctx context.Context, mu *sync.Mutex, key string, began *flight[L], load func(context.Context) (V, error),
	land func(value V, leased bool) (L, func())) {
	defer began.cancel()
	var value V
	var err error
	returned := false
	defer func() {
		var panicked any
		if !returned {
			err = errors.New("local model loader ended before it returned")
			if panicked = recover(); panicked != nil {
				err = errors.New("local model loader panicked")
				log.Error().Str("panic", fmt.Sprint(panicked)).Bytes("stack", debug.Stack()).Msg("Local model loader panicked")
			}
		}
		var after func()
		mu.Lock()
		delete(f.flying, key)
		switch {
		case err == nil:
			began.lease, after = land(value, began.leader)
			began.leased = began.leader
		case began.leader:
			began.err, began.panicked = err, panicked
		case began.abandoned && panicked == nil:
			began.err = context.Canceled
		default:
			began.err = err
		}
		close(began.done)
		mu.Unlock()
		if after != nil {
			after()
		}
	}()
	value, err = load(ctx)
	returned = true
}
