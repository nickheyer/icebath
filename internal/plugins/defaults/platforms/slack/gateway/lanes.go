package gateway

import (
	"context"
	"sync"
)

// lanes keeps each session's slash commands in the order Slack delivered them. Every command is handled on its own goroutine and looks
// up its channel and person first, so a slow lookup for one command would let a later command of the same session reach the gateway
// before it. A command takes its session's next slot where commands arrive in order, and hands over only after the command ahead of
// it did. The zero value is ready to use.
type lanes struct {
	mu sync.Mutex
	// Slot of the newest command still on its way to the gateway, keyed by session.
	tails map[string]chan struct{}
}

// turn is one command's place in its session's lane: the slot of the command ahead, nil when none, and its own slot, which opens once
// it handed over. The zero turn waits for nothing and holds nothing up.
type turn struct {
	key   string
	ahead <-chan struct{}
	slot  chan struct{}
}

// take reserves the next slot of the lane key, or returns the zero turn when key is "".
func (l *lanes) take(key string) turn {
	if key == "" {
		return turn{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tails == nil {
		l.tails = map[string]chan struct{}{}
	}
	held := turn{key: key, ahead: l.tails[key], slot: make(chan struct{})}
	l.tails[key] = held.slot
	return held
}

// wait blocks until the command ahead of held handed over, or ctx ends.
func (held turn) wait(ctx context.Context) {
	if held.ahead == nil {
		return
	}
	select {
	case <-held.ahead:
	case <-ctx.Done():
	}
}

// release opens held's slot once the command ahead of it handed over too, so a command that ends early never lets the one behind it
// pass unfinished earlier work. The wait for the command ahead ends with ctx.
func (l *lanes) release(ctx context.Context, held turn) {
	if held.slot == nil {
		return
	}
	open := func() {
		close(held.slot)
		l.mu.Lock()
		if l.tails[held.key] == held.slot {
			delete(l.tails, held.key)
		}
		l.mu.Unlock()
	}
	if held.ahead == nil {
		open()
		return
	}
	select {
	case <-held.ahead:
		open()
		return
	default:
	}
	go func() {
		held.wait(ctx)
		open()
	}()
}
