package server

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// keyedLocks allows one holder at a time for each key.
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]*keyedLock
}

// keyedLock is the lock for one key, with the number of callers that hold the lock or wait to hold it.
type keyedLock struct {
	sync.Mutex
	users int
}

// lock waits for the key and holds it. The function it returns releases the key.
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

// turnGates allows one turn at a time for each session id in this process, even across runs. When a session's earlier run is still ending
// its turn, the session's new run waits for that turn before it starts a turn.
type turnGates struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// enter waits until the session has no turn running in this process, then holds the gate for the turn about to start. The function it
// returns releases the gate, and only its first call has an effect.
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

// idle waits until the session has no turn running in this process.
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

// summaryLock is the compression lock in the store that one summary of a session holds while it runs, so no other summary of the session
// runs at the same time, in this process or in another process that shares the store. Its refresher renews it from the take on, and the
// summary runs under ctx, which ends with the failure of the store when a renewal finds the store file replaced. A summary that a root
// turn makes takes it inside the turn lease of its conversation, which the turn holds from enter to its end, as upstream takes the lock
// inside the turn's lease.
type summaryLock struct {
	coordination authority.Coordination
	// session is the session the lock is on, and holder the text it is held under: the process key, then the session and an id of this
	// summary, so two summaries of the session in this process hold it apart
	session, holder string
	// ttl is how long the lock lasts from a take or a renewal, and clock what its waits are timed on
	ttl   time.Duration
	clock agentClock
	// parent is the context the lock was taken under, whose values the release keeps after it ended
	parent context.Context
	ctx    context.Context
	end    context.CancelCauseFunc
	// done is closed once the refresher returned
	done chan struct{}
}

// compressionOf takes the compression lock of the session in the store for one summary and starts its refresher. A lock that another
// summary holds, in this process or in another, answers a nil lock with the holder of that lock, empty when it can't be read, and the
// summary is deferred, and so does a take that the store failed, which the store logged. A take that returns an error, from a store whose
// file was replaced or from the end of ctx, returns that error after it let go of whatever the take may have written.
func (a *Agent) compressionOf(ctx context.Context, store sessions.Store, session string) (*summaryLock, string, error) {
	coordination := store.Coordination()
	holder := authority.LeaseHolder(a.processKey(), session+":"+strs.Random(8))
	l := newSummaryLock(ctx, coordination, session, holder)
	l.clock = a.timing()
	taken, err := coordination.TryCompressionLock(ctx, session, holder, l.ttl)
	if err != nil {
		l.end(nil)
		// A take that failed may have been written before it reported, and the release deletes a lock of this holder alone
		if err := coordination.ReleaseCompressionLock(context.WithoutCancel(ctx), session, holder); err != nil {
			log.Debug().Str("session", session).Err(err).Msg("Could not let go of a compression lock whose take failed")
		}
		return nil, "", err
	}
	if !taken {
		l.end(nil)
		other, err := coordination.CompressionLockHolder(ctx, session)
		if err != nil {
			log.Debug().Str("session", session).Err(err).Msg("Could not read who holds the compression lock of the session")
		}
		return nil, other, nil
	}
	go l.keep(lockRenewal(l.ttl))
	return l, "", nil
}

// newSummaryLock returns the lock of holder on the session, lasting authority.CompressionLockTTL from each take or renewal and timed on real
// time, with the context the summary runs under, before its refresher starts.
func newSummaryLock(ctx context.Context, coordination authority.Coordination, session, holder string) *summaryLock {
	held, end := context.WithCancelCause(ctx)
	return &summaryLock{coordination: coordination, session: session, holder: holder, ttl: authority.CompressionLockTTL, clock: realClock{},
		parent: ctx, ctx: held, end: end, done: make(chan struct{})}
}

// lockRenewal returns how often a lock of the lifetime is renewed, half its lifetime but at least every second and at most every minute,
// and after how many renewals in a row that did not land its refresher stops: as many as fit in one lifetime, and at least one, so a lock
// is never kept past one lifetime without a renewal that landed.
func lockRenewal(ttl time.Duration) (time.Duration, int) {
	every := max(time.Second, min(time.Minute, ttl/2))
	return every, max(1, int(ttl/every))
}

// keep renews the lock at once and then every interval until the summary ends. It stops renewing after most renewals in a row found the
// lock gone or the store failing. A renewal that returns an error, from a store whose file was replaced, ends the summary with that error.
func (l *summaryLock) keep(every time.Duration, most int) {
	defer close(l.done)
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
			log.Warn().Str("session", l.session).Err(err).Msg("The compression lock could not be renewed, so the summary stops")
			l.end(err)
			return
		case kept:
			missed = 0
		default:
			if missed++; missed >= most {
				log.Debug().Str("session", l.session).Int("missed", missed).Msg("The compression lock was not renewed in a row as often as " +
					"fits in its lifetime, so it is no longer renewed")
				return
			}
		}
	}
}

// renew sets the lock to last a whole lifetime from now, right before the summary is stored, so the lock can't lapse while the store
// writes and no other summary holds the session meanwhile. A lock that another holder took, or one that is gone, refuses the store with
// fault.ErrCompressionBusy, and a summary that its refresher ended returns the failure that ended it.
func (l *summaryLock) renew(ctx context.Context) error {
	if l.ctx.Err() != nil {
		return l.failure(ctx, l.ctx.Err())
	}
	kept, err := l.coordination.RefreshCompressionLock(ctx, l.session, l.holder, l.ttl)
	switch {
	case err != nil:
		return err
	case !kept:
		return fault.CompressionBusy(l.session, "The summary of session "+l.session+" lost its lock before it was saved, so nothing was "+
			"written.")
	}
	return nil
}

// failure returns the error that a summary under the lock ends with for err: the failure of the store that ended the summary while ctx
// goes on, and err otherwise.
func (l *summaryLock) failure(ctx context.Context, err error) error {
	if ctx.Err() == nil && l.ctx.Err() != nil {
		if cause := context.Cause(l.ctx); cause != nil {
			return cause
		}
	}
	return err
}

// release stops the refresher and deletes the lock while it names this summary, whatever the summary came to. The release runs after the
// summary's context ended too, since a release whose context ended leaves the lock to its expiry.
func (l *summaryLock) release() {
	l.end(nil)
	<-l.done
	if err := l.coordination.ReleaseCompressionLock(context.WithoutCancel(l.parent), l.session, l.holder); err != nil {
		log.Warn().Str("session", l.session).Err(err).Msg("Could not let go of the compression lock, so it lasts until it expires")
	}
}
