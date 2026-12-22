package server

import (
	"sync"
	"time"
)

// settle is how long a watch waits after it hears a change for more changes before it builds the standing again.
const settle = time.Second

// changes turns change notifications into at most one wake each settle, on a channel of one, so a burst of changes costs one build.
type changes struct {
	mu    sync.Mutex
	timer *time.Timer
	ended bool
	// Signaled once settle passed since the first change after the last wake.
	woke chan struct{}
}

func newChanges() *changes {
	return &changes{woke: make(chan struct{}, 1)}
}

// heard starts the settle timer unless one runs. It never blocks, so it can be called while the caller holds locks of its own.
func (c *changes) heard() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended || c.timer != nil {
		return
	}
	c.timer = time.AfterFunc(settle, c.wake)
}

// wake signals woke without blocking.
func (c *changes) wake() {
	c.mu.Lock()
	c.timer = nil
	c.mu.Unlock()
	select {
	case c.woke <- struct{}{}:
	default:
	}
}

// stop cancels a pending wake and ignores later changes.
func (c *changes) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}
