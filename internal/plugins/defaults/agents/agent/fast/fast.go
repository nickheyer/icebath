package fast

import (
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Window tracks the temporary fast-tier window for an interactive reply.
type Window struct {
	mu    sync.Mutex
	until time.Time
	// length is the window duration opened for the current reply, or 0 if inactive.
	length time.Duration
}

// Begin resets the window and opens it for length when tier is bounded, watched is true, length > 0, and (for cold tier) first is true.
// It reports whether the window opened.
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

// Extend restarts the active reply's fast-tier window on user interaction, returning false if no window was opened.
func (w *Window) Extend(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.length == 0 {
		return false
	}
	w.until = now.Add(w.length)
	return true
}

// Open reports whether requests at now should request the fast tier.
func (w *Window) Open(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return now.Before(w.until)
}

// Until returns when the window closes, or the zero time if closed.
func (w *Window) Until(now time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !now.Before(w.until) {
		return time.Time{}
	}
	return w.until
}

// Close clears the fast-tier window.
func (w *Window) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.until, w.length = time.Time{}, 0
}
