package fast

import (
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The while during which the requests of a session ask for the faster tier, where its speed opens one
type Window struct {
	mu    sync.Mutex
	until time.Time
	// Length the reply running opened it for, zero when it opened none
	length time.Duration
}

// Begin is called when a reply starts. It closes the window, then opens it for length from now when the tier is bounded, a user is
// waiting on the reply, and, for the cold tier, the reply is the session's first. A length of zero or less leaves the window closed. It
// reports whether the window opened.
func (w *Window) Begin(tier string, first, watched bool, length time.Duration, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.until, w.length = time.Time{}, 0
	if !provider.BoundedTier(tier) || !watched || tier == provider.SpeedCold && !first || length <= 0 {
		return false
	}
	w.until, w.length = now.Add(length), length
	return true
}

// The user did what shows they are at the keyboard, such as steering the reply or answering its question: a window the reply opened runs
// its whole length again from now, open or closed since. Whether the reply opened one
func (w *Window) Extend(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.length == 0 {
		return false
	}
	w.until = now.Add(w.length)
	return true
}

// Whether a request sent now asks for the faster tier
func (w *Window) Open(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return now.Before(w.until)
}

// When the window closes, zero while it is closed
func (w *Window) Until(now time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !now.Before(w.until) {
		return time.Time{}
	}
	return w.until
}

// Closes the window, as a change of the session's speed does
func (w *Window) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.until, w.length = time.Time{}, 0
}
