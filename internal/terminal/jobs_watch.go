package terminal

import "sync"

// subscribers holds the change signals of the clients that watch the background process list.
type subscribers struct {
	mu sync.Mutex
	// Each signal holds at most one waiting change: a watcher that has not read it yet gets no second one, so a change never waits on a
	// slow reader and every reader catches up with one read of the list.
	signals map[chan struct{}]struct{}
}

// Watching returns a channel that receives a signal each time a background process starts, ends, moves to another session, has its
// live view closed, or leaves the list, and the function that stops the signals. Signals coalesce: one signal may stand for many
// changes, so a reader reads the whole list again on each one.
func (r *Jobs) Watching() (<-chan struct{}, func()) {
	signal := make(chan struct{}, 1)
	r.subscribers.mu.Lock()
	if r.subscribers.signals == nil {
		r.subscribers.signals = map[chan struct{}]struct{}{}
	}
	r.subscribers.signals[signal] = struct{}{}
	r.subscribers.mu.Unlock()
	return signal, func() {
		r.subscribers.mu.Lock()
		delete(r.subscribers.signals, signal)
		r.subscribers.mu.Unlock()
	}
}

// changed signals every watcher of the process list without blocking. It may run under r.mu or a job's lock.
func (r *Jobs) changed() {
	r.subscribers.mu.Lock()
	defer r.subscribers.mu.Unlock()
	for signal := range r.subscribers.signals {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
}
