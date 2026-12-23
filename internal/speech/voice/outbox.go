package voice

import (
	"context"
	"errors"
	"sync"
	"time"

	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// Outbox limits.
const (
	// audioAhead is the number of audio bytes an outbox holds before an owner's audio waits, and before a watcher's audio is dropped
	audioAhead = 2 << 20
	// audioWait is how long reply audio waits for a stream that does not take it before the reading is cut
	audioWait = 30 * time.Second
)

// errStalled is what an owner's audio put returns after its stream took nothing for audioWait.
var errStalled = errors.New("The client did not take the reply audio for 30 seconds.")

// outbox queues the events of a conversation for one stream: the client that owns it, a watcher, or voice mode here. Events other
// than audio never wait and are never dropped.
type outbox struct {
	mu     sync.Mutex
	items  []*speechv1.DuplexEvent
	bytes  int
	wake   chan struct{}
	room   chan struct{}
	closed bool
	// watcher drops audio past audioAhead instead of waiting for room
	watcher bool
}

// newOutbox returns an empty outbox.
func newOutbox(watcher bool) *outbox {
	return &outbox{wake: make(chan struct{}, 1), room: make(chan struct{}, 1), watcher: watcher}
}

// signal wakes whoever waits on ch.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// put queues an event that is not audio.
func (o *outbox) put(event *speechv1.DuplexEvent) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	o.items = append(o.items, event)
	signal(o.wake)
}

// audio queues an audio event, waiting while the outbox holds audioAhead bytes. A watcher's audio is dropped instead of waiting.
func (o *outbox) audio(ctx context.Context, event *speechv1.DuplexEvent) error {
	size := len(event.GetAudio().GetData())
	deadline := time.NewTimer(audioWait)
	defer deadline.Stop()
	for {
		o.mu.Lock()
		switch {
		case o.closed:
			o.mu.Unlock()
			return nil
		case o.bytes+size <= audioAhead || o.bytes == 0:
			o.items = append(o.items, event)
			o.bytes += size
			signal(o.wake)
			o.mu.Unlock()
			return nil
		case o.watcher:
			o.mu.Unlock()
			return nil
		}
		o.mu.Unlock()
		select {
		case <-o.room:
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errStalled
		}
	}
}

// dropAudio drops the audio events not sent yet, after the reply they belong to was cut.
func (o *outbox) dropAudio() {
	o.mu.Lock()
	defer o.mu.Unlock()
	kept := o.items[:0]
	for _, event := range o.items {
		if event.GetAudio() == nil {
			kept = append(kept, event)
		}
	}
	clear(o.items[len(kept):])
	o.items, o.bytes = kept, 0
	signal(o.room)
}

// next returns the next event, waiting for one, or false once the outbox is closed and empty or ctx ended.
func (o *outbox) next(ctx context.Context) (*speechv1.DuplexEvent, bool) {
	for {
		o.mu.Lock()
		if len(o.items) > 0 {
			event := o.items[0]
			o.items[0] = nil
			o.items = o.items[1:]
			o.bytes -= len(event.GetAudio().GetData())
			o.mu.Unlock()
			signal(o.room)
			return event, true
		}
		closed := o.closed
		o.mu.Unlock()
		if closed {
			return nil, false
		}
		select {
		case <-o.wake:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// close ends the outbox after the events queued so far.
func (o *outbox) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	signal(o.wake)
	signal(o.room)
}
