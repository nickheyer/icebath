package connections

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
)

// AlreadyOpen reports that a session already has an open operation.
type AlreadyOpen struct {
	Existing string
}

func (e *AlreadyOpen) Error() string {
	return fmt.Sprintf("A connection operation is already open in this session (%s). It settles when the user answers it in their "+
		"client, chooses to continue, or at its deadline. Do not start another.", e.Existing)
}

// Live holds the open operation of each session, one per profile and session, and the clients watching them. The profile is part of
// the key because two profiles can carry the same session key.
type Live struct {
	mu       sync.Mutex
	open     map[slot]*Operation
	watchers map[*watcher]bool
}

type slot struct {
	profile, session string
}

// watching filters frames to a profile and, when session is set, one session of it.
type watching struct {
	profile, session string
}

func (w watching) sees(profile, session string) bool {
	return w.profile == profile && (w.session == "" || w.session == session)
}

// watcher is one client's subscription. It keeps only the newest frame of each operation until the client reads it, so a client that
// falls behind skips frames a newer one replaced but never misses the latest state of an operation, its settlement included.
type watcher struct {
	watching
	mu      sync.Mutex
	pending map[string]*Operation
	// Operation ids in the order their first unread frame arrived.
	order []string
	ready chan struct{}
}

// put queues frame, replacing an unread older frame of the same operation, and wakes the reader.
func (w *watcher) put(frame *Operation) {
	w.mu.Lock()
	switch old, ok := w.pending[frame.ID]; {
	case !ok:
		w.order = append(w.order, frame.ID)
	case old.Seq > frame.Seq:
		w.mu.Unlock()
		return
	}
	w.pending[frame.ID] = frame
	w.mu.Unlock()
	select {
	case w.ready <- struct{}{}:
	default:
	}
}

// take returns the unread frames in arrival order and empties the queue.
func (w *watcher) take() []*Operation {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]*Operation, 0, len(w.order))
	for _, id := range w.order {
		out = append(out, w.pending[id])
	}
	clear(w.pending)
	w.order = w.order[:0]
	return out
}

// NewLive returns an empty registry of open operations.
func NewLive() *Live {
	return &Live{open: map[slot]*Operation{}, watchers: map[*watcher]bool{}}
}

// Open registers op as its session's open operation and starts delivering its frames to watchers. A session whose operation has not
// settled refuses a second one with *AlreadyOpen.
func (l *Live) Open(op *Operation) error {
	key := slot{op.Profile, op.Session}
	l.mu.Lock()
	if existing := l.open[key]; existing != nil && !existing.Done() {
		l.mu.Unlock()
		return &AlreadyOpen{Existing: existing.ID}
	}
	op.mu.Lock()
	op.publish = l.publish
	op.mu.Unlock()
	l.open[key] = op
	l.mu.Unlock()
	described := make([]string, 0, len(op.Targets))
	for _, t := range op.Targets {
		described = append(described, string(t.Kind)+":"+t.Name+":"+t.Action)
	}
	log.Info().Str("op", op.ID).Str("targets", strings.Join(described, ", ")).Msg("connection operation opened")
	return nil
}

// Close removes op from its session's slot when it still holds it.
func (l *Live) Close(op *Operation) {
	key := slot{op.Profile, op.Session}
	l.mu.Lock()
	if l.open[key] == op {
		delete(l.open, key)
	}
	l.mu.Unlock()
}

// Current returns the session's open operation, or nil when there is none or it has settled.
func (l *Live) Current(profile, session string) *Operation {
	l.mu.Lock()
	op := l.open[slot{profile, session}]
	l.mu.Unlock()
	if op == nil || op.Done() {
		return nil
	}
	return op
}

// Get returns the session's registered operation with the given id, settled or not, so a client can only answer its own session's
// operation.
func (l *Live) Get(profile, session, id string) *Operation {
	l.mu.Lock()
	defer l.mu.Unlock()
	if op := l.open[slot{profile, session}]; op != nil && op.ID == id {
		return op
	}
	return nil
}

// ByID returns the profile's open operation with the given id in any session, or nil.
func (l *Live) ByID(profile, id string) *Operation {
	l.mu.Lock()
	var found *Operation
	for key, op := range l.open {
		if key.profile == profile && op.ID == id {
			found = op
			break
		}
	}
	l.mu.Unlock()
	if found == nil || found.Done() {
		return nil
	}
	return found
}

// Watch streams frames of the profile's operations, or of one session's when session is set, until ctx ends. It first replays a
// snapshot of every matching open operation, so a client that missed a frame restores the prompt with the server's deadline, then a
// mark with Listed set, so the client knows it has every open one.
func (l *Live) Watch(ctx context.Context, profile, session string) <-chan *Operation {
	w := &watcher{watching: watching{profile: profile, session: session}, pending: map[string]*Operation{}, ready: make(chan struct{}, 1)}
	l.mu.Lock()
	for key, op := range l.open {
		if w.sees(key.profile, key.session) && !op.Done() {
			w.put(op.Snapshot())
		}
	}
	// The mark has the empty ID, which no operation has, so it stays after the snapshots and no later frame replaces it.
	w.put(&Operation{Listed: true})
	l.watchers[w] = true
	l.mu.Unlock()
	out := make(chan *Operation)
	go func() {
		defer close(out)
		defer func() {
			l.mu.Lock()
			delete(l.watchers, w)
			l.mu.Unlock()
		}()
		for {
			for _, frame := range w.take() {
				select {
				case out <- frame:
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-w.ready:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// Watched reports whether a client watches this one session's operations, which decides whether the user can be asked. A client watching
// every session of the profile observes frames but does not answer for sessions it may not show, such as a messaging chat.
func (l *Live) Watched(profile, session string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for w := range l.watchers {
		if w.profile == profile && w.session != "" && w.session == session {
			return true
		}
	}
	return false
}

// publish queues a frame for every matching watcher without blocking.
func (l *Live) publish(frame *Operation) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for w := range l.watchers {
		if w.sees(frame.Profile, frame.Session) {
			w.put(frame)
		}
	}
}
