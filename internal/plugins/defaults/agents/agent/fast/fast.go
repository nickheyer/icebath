package fast

import (
	"sync"
	"time"
)

// Speeds that ask for the faster tier for a while rather than with every request, as the provider host names their tiers: for a while
// after each message a person sends, and the same on a chat's first reply alone
const (
	Auto = "auto"
	Cold = "cold"
)

const (
	// How long the window stays open while no setting says
	Length = time.Minute
	// How long a model whose provider refused the faster tier is not asked for it again
	Again = time.Hour
)

// Whether the tier opens a window rather than asking with every request
func Bounded(tier string) bool {
	return tier == Auto || tier == Cold
}

// The while during which the requests of a session ask for the faster tier, where its speed opens one
type Window struct {
	mu    sync.Mutex
	until time.Time
	// Length the reply running opened it for, zero when it opened none
	length time.Duration
}

// A reply starts: the window closes, then opens for the length from now where the tier opens one, a person waits on the reply, and for
// cold only where the reply is the session's first. A length below zero opens none. Whether it opened
func (w *Window) Begin(tier string, first, watched bool, length time.Duration, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.until, w.length = time.Time{}, 0
	if !Bounded(tier) || !watched || tier == Cold && !first || length <= 0 {
		return false
	}
	w.until, w.length = now.Add(length), length
	return true
}

// The person did what shows they are at the keyboard, such as steering the reply or answering its question: a window the reply opened runs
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

// Models whose provider refused the faster tier for the session's account, which its requests leave it out for until Again passed
type Latch struct {
	mu     sync.Mutex
	models map[string]time.Time
}

// Marks the model refused from now on, true when it was not marked already
func (l *Latch) Mark(model string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if model == "" || l.held(model, now) {
		return false
	}
	if l.models == nil {
		l.models = map[string]time.Time{}
	}
	l.models[model] = now.Add(Again)
	return true
}

// Whether requests to the model leave the faster tier out now
func (l *Latch) Latched(model string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held(model, now)
}

// When the model is asked for the faster tier again, zero for one that is not left out
func (l *Latch) Until(model string, now time.Time) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held(model, now) {
		return time.Time{}
	}
	return l.models[model]
}

// Every model left out now, with when it is asked for the faster tier again
func (l *Latch) Held(now time.Time) map[string]time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]time.Time{}
	for model := range l.models {
		if l.held(model, now) {
			out[model] = l.models[model]
		}
	}
	return out
}

// Whether the model is left out now, a mark whose time passed let go of, l.mu held
func (l *Latch) held(model string, now time.Time) bool {
	until, ok := l.models[model]
	if ok && !now.Before(until) {
		delete(l.models, model)
		return false
	}
	return ok
}
