package server

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// keyedLocks provides per-key mutual exclusion.
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]*keyedLock
}

// keyedLock is a reference-counted mutex for a single key.
type keyedLock struct {
	sync.Mutex
	users int
}

// lock acquires the mutex for key and returns an unlock function.
func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	if k.held == nil {
		k.held = map[string]*keyedLock{}
	}
	l := k.held[key]
	if l == nil {
		l = &keyedLock{}
		k.held[key] = l
	}
	l.users++
	k.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		if l.users--; l.users == 0 {
			delete(k.held, key)
		}
		k.mu.Unlock()
	}
}

// turnGates serializes turns per session ID across runs in this process.
type turnGates struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// enter waits until no turn is active for id, acquires the gate, and returns a one-shot release function.
func (g *turnGates) enter(ctx context.Context, id string) (func(), error) {
	for {
		g.mu.Lock()
		if g.held == nil {
			g.held = map[string]chan struct{}{}
		}
		busy, taken := g.held[id]
		if !taken {
			done := make(chan struct{})
			g.held[id] = done
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					if g.held[id] == done {
						delete(g.held, id)
					}
					g.mu.Unlock()
					close(done)
				})
			}, nil
		}
		g.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// idle waits until no turn is active for id.
func (g *turnGates) idle(ctx context.Context, id string) error {
	g.mu.Lock()
	busy, taken := g.held[id]
	g.mu.Unlock()
	if !taken {
		return nil
	}
	select {
	case <-busy:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// summaryLock holds a store compression lock and refreshes it in the background while the summary runs.
type summaryLock struct {
	coordination authority.Coordination
	// Target session ID and unique lock holder ID (<processKey>:<session>:<random>).
	session, holder string
	// Lock lifetime and clock used for renewal timers.
	ttl   time.Duration
	clock agentClock
	// Parent context (used for release after cancellation), lock context, and cancel function.
	parent context.Context
	ctx    context.Context
	end    context.CancelCauseFunc
	// Closed when the renewal goroutine exits.
	done chan struct{}
}

// compressionOf acquires a store compression lock for session and starts its background refresher, returning the current holder if busy.
func (a *Agent) compressionOf(ctx context.Context, store sessions.Store, session string) (*summaryLock, string, error) {
	coordination := store.Coordination()
	holder := authority.LeaseHolder(a.processKey(), session+":"+strs.Random(8))
	l := newSummaryLock(ctx, coordination, session, holder)
	l.clock = a.timing()
	taken, err := coordination.TryCompressionLock(ctx, session, holder, l.ttl)
	if err != nil {
		l.end(nil)
		// Release any lock that may have been written before TryCompressionLock reported an error.
		if err := coordination.ReleaseCompressionLock(context.WithoutCancel(ctx), session, holder); err != nil {
			log.Debug().Str("session", session).Err(err).Msg("Failed to release compression lock after failed acquisition")
		}
		return nil, "", err
	}
	if !taken {
		l.end(nil)
		other, err := coordination.CompressionLockHolder(ctx, session)
		if err != nil {
			log.Debug().Str("session", session).Err(err).Msg("Failed to read compression lock holder")
		}
		return nil, other, nil
	}
	go l.keep(lockRenewal(l.ttl))
	return l, "", nil
}

// newSummaryLock initializes a summaryLock with cancellation and TTL before starting its refresher.
func newSummaryLock(ctx context.Context, coordination authority.Coordination, session, holder string) *summaryLock {
	held, end := context.WithCancelCause(ctx)
	return &summaryLock{coordination: coordination, session: session, holder: holder, ttl: authority.CompressionLockTTL, clock: realClock{},
		parent: ctx, ctx: held, end: end, done: make(chan struct{})}
}

// lockRenewal returns the renewal interval (half TTL, clamped to [1s, 1m]) and max consecutive missed renewals before stopping.
func lockRenewal(ttl time.Duration) (time.Duration, int) {
	every := max(time.Second, min(time.Minute, ttl/2))
	return every, max(1, int(ttl/every))
}

// keep periodically refreshes the compression lock until cancelled, store errors occur, or consecutive misses reach most.
func (l *summaryLock) keep(every time.Duration, most int) {
	defer close(l.done)
	defer spared("renewing a summary lock")
	for missed, wait := 0, time.Duration(0); ; wait = every {
		due, stop := l.clock.NewTimer(wait)
		select {
		case <-l.ctx.Done():
			stop()
			return
		case <-due:
		}
		kept, err := l.coordination.RefreshCompressionLock(l.ctx, l.session, l.holder, l.ttl)
		switch {
		case l.ctx.Err() != nil:
			return
		case err != nil:
			log.Warn().Str("session", l.session).Err(err).Msg("Compression lock renewal failed, stopping summary")
			l.end(err)
			return
		case kept:
			missed = 0
		default:
			if missed++; missed >= most {
				log.Debug().Str("session", l.session).Int("missed", missed).Msg("Compression lock missed maximum consecutive renewals, stopping refresher")
				return
			}
		}
	}
}

// renew refreshes the lock for a full TTL before persisting the summary, returning ErrCompressionBusy if lost.
func (l *summaryLock) renew(ctx context.Context) error {
	if l.ctx.Err() != nil {
		return l.failure(ctx, l.ctx.Err())
	}
	kept, err := l.coordination.RefreshCompressionLock(ctx, l.session, l.holder, l.ttl)
	switch {
	case err != nil:
		return err
	case !kept:
		return fault.CompressionBusy(l.session, "Session "+l.session+" summary lost its lock before it was saved, so nothing was "+
			"written.")
	}
	return nil
}

// failure returns the store error that cancelled the lock if ctx is still active, otherwise err.
func (l *summaryLock) failure(ctx context.Context, err error) error {
	if ctx.Err() == nil && l.ctx.Err() != nil {
		if cause := context.Cause(l.ctx); cause != nil {
			return cause
		}
	}
	return err
}

// release stops the refresher and releases the lock using the uncancelled parent context.
func (l *summaryLock) release() {
	l.end(nil)
	<-l.done
	if err := l.coordination.ReleaseCompressionLock(context.WithoutCancel(l.parent), l.session, l.holder); err != nil {
		log.Warn().Str("session", l.session).Err(err).Msg("Failed to release compression lock, leaving it to expire naturally")
	}
}
