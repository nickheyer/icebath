package sessions

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Open retry backoff: the first wait after a failed open and the longest one.
const (
	openFirstWait = time.Second
	openMostWait  = time.Minute
)

// openBackoff spaces out attempts to open a database file that failed to open. Callers inside the wait get the last failure at once
// instead of each running the whole open again; the first use after the wait tries again. Opens run under store.mu, so an attempt is
// already single flight.
type openBackoff struct {
	mu sync.Mutex
	// path is the database file the failures belong to; a different configured path starts over.
	path     string
	failures int
	next     time.Time
	err      error
}

// retrying is the error returned while a failed open's backoff has not passed. It keeps the original failure in its chain.
type retrying struct {
	err   error
	retry time.Time
}

func (r *retrying) Error() string {
	return strs.Sentence(r.err.Error()) + " icebath tries to open it again in " + strs.Span(max(time.Until(r.retry), time.Second).Round(time.Second)) + "."
}

func (r *retrying) Unwrap() error { return r.err }

// held returns the retrying error while path is inside the backoff of a failed open, or nil when an attempt may run.
func (o *openBackoff) held(path string, now time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failures == 0 || o.path != path || !now.Before(o.next) {
		return nil
	}
	return &retrying{err: o.err, retry: o.next}
}

// settle records the outcome of an open of path. A failure doubles the wait, up to openMostWait, and returns the failures in a row with
// the time of the next attempt; a success clears the backoff and reports whether the store was failing before. Cancellation and
// contention with another process opening the file are not failures of the file, so they leave the backoff as it was, return no
// failures, and the next use retries at once.
func (o *openBackoff) settle(path string, err error, now time.Time) (recovered bool, failures int, retry time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.path != path {
		o.path, o.failures, o.next, o.err = path, 0, time.Time{}, nil
	}
	switch {
	case err == nil:
		recovered = o.failures > 0
		o.failures, o.next, o.err = 0, time.Time{}, nil
		return recovered, 0, time.Time{}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, fault.ErrContention):
		return false, 0, time.Time{}
	}
	o.failures++
	o.next, o.err = now.Add(min(openFirstWait<<min(o.failures-1, 30), openMostWait)), err
	return false, o.failures, o.next
}

// state reports the backoff as a sessions.Opening.
func (o *openBackoff) state(now time.Time) sessions.Opening {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failures == 0 {
		return sessions.Opening{Status: sessions.OpenOK}
	}
	state := sessions.Opening{Status: sessions.OpenUnavailable, Failures: o.failures, Retry: o.next, Reason: o.err.Error(), Err: o.err}
	if !now.Before(o.next) {
		state.Status = sessions.OpenRetrying
	}
	return state
}

// clear forgets failures, for a restore or settings change that put a different file in place.
func (o *openBackoff) clear() {
	o.mu.Lock()
	o.failures, o.next, o.err = 0, time.Time{}, nil
	o.mu.Unlock()
}

// Opening reports the store's failed open attempts, if any.
func (s *store) Opening() sessions.Opening {
	return s.opening.state(time.Now())
}

// noteOpen records the outcome of an open attempt: it logs and tells every window once when the store first becomes unavailable and again
// when it recovers, so a broken database never goes unnoticed while nothing is saved.
func (s *store) noteOpen(path string, err error) {
	now := time.Now()
	recovered, failures, retry := s.opening.settle(path, err, now)
	switch {
	case failures == 1:
		log.Warn().Str("path", path).Err(err).Msg("Session database could not be opened; retrying with backoff")
		s.registry.Tell("The session database could not be opened, so sessions are not being saved. " + strs.Sentence(err.Error()) +
			" icebath keeps trying to open it.")
	case failures > 1:
		log.Warn().Str("path", path).Err(err).Int("failures", failures).Dur("retry", retry.Sub(now)).
			Msg("Session database still could not be opened")
	case recovered:
		log.Info().Str("path", path).Msg("Session database recovered")
		s.registry.Tell("The session database is available again, and sessions are being saved.")
	}
}
