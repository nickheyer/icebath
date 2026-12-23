package server

import (
	"context"
	"slices"
	"sync"

	uninstallv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/uninstall/v1"
)

// ranMost is how many uninstalls started with a request ID running holds, the oldest forgotten first.
const ranMost = 16

// running holds the uninstalls Run started for a request ID while they run and for a while after, so a Run stream sent again with the
// same ID follows the uninstall the first one started, from its first event, instead of starting another. The zero value is ready to use.
type running struct {
	mu    sync.Mutex
	taken map[string]*ran
	// Keys of taken in the order their first request arrived, the oldest first
	order []string
}

// ran is one uninstall Run started for a request ID: the events it sent so far and how it ended.
type ran struct {
	mu     sync.Mutex
	events []*uninstallv1.Event
	// changed closes when an event is added or the uninstall ends, and a new one takes its place
	changed chan struct{}
	ended   bool
	failed  error
}

// hold returns the uninstall held under key, or holds a new one and reports that the caller's request is the first under key.
func (r *running) hold(key string) (*ran, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if held := r.taken[key]; held != nil {
		return held, false
	}
	if r.taken == nil {
		r.taken = map[string]*ran{}
	}
	held := &ran{changed: make(chan struct{})}
	r.taken[key] = held
	r.order = append(r.order, key)
	if over := len(r.order) - ranMost; over > 0 {
		for _, old := range r.order[:over] {
			delete(r.taken, old)
		}
		r.order = slices.Delete(r.order, 0, over)
	}
	return held, true
}

// drop forgets held, the uninstall held under key, so a request sent again with its ID starts an uninstall again.
func (r *running) drop(key string, held *ran) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.taken[key] != held {
		return
	}
	delete(r.taken, key)
	if at := slices.Index(r.order, key); at >= 0 {
		r.order = slices.Delete(r.order, at, at+1)
	}
}

// add records event and wakes the streams that follow the uninstall.
func (u *ran) add(event *uninstallv1.Event) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.events = append(u.events, event)
	close(u.changed)
	u.changed = make(chan struct{})
}

// end records how the uninstall ended, err nil for one that sent its summary, and wakes the streams that follow it.
func (u *ran) end(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ended, u.failed = true, err
	close(u.changed)
	u.changed = make(chan struct{})
}

// follow sends the events of the uninstall to send from the first on, as they come, and once the uninstall ended and its last event was
// sent returns how it ended. It returns early with the error of send, or of ctx when the stream ends first.
func (u *ran) follow(ctx context.Context, send func(*uninstallv1.Event) error) error {
	sent := 0
	for {
		u.mu.Lock()
		events, ended, failed, changed := u.events[sent:], u.ended, u.failed, u.changed
		u.mu.Unlock()
		for _, event := range events {
			if err := send(event); err != nil {
				return err
			}
		}
		sent += len(events)
		if ended {
			return failed
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
