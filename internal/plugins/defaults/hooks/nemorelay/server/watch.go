package server

import (
	"context"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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

// filed follows one file through OS notifications or, while those are not trusted, through a look at the file's version each settle.
type filed struct {
	watch   *fsx.Watch
	path    string
	version string
}

// follow starts following the file at path.
func follow(path string) *filed {
	version, _ := fsx.Settled(path)
	return &filed{watch: fsx.NewWatch(path), path: path, version: version}
}

// close stops following the file.
func (f *filed) close() {
	f.watch.Close()
}

// await follows the file at path, which replaces the one followed so far when it differs, telling moved of each change to it, until
// moved wakes. It reports false when ctx ended first.
func (f *filed) await(ctx context.Context, moved *changes, path string) bool {
	if path != f.path {
		f.path = path
		f.version, _ = fsx.Settled(path)
		f.watch.Set(path)
	}
	for {
		var timer *time.Timer
		var tick <-chan time.Time
		if !f.watch.Trusted() {
			timer = time.NewTimer(settle)
			tick = timer.C
		}
		woke := false
		select {
		case <-ctx.Done():
		case <-moved.woke:
			woke = true
		case <-f.watch.Changed():
			moved.heard()
		case <-tick:
			if version, _ := fsx.Settled(f.path); version != f.version {
				f.version = version
				moved.heard()
			}
		}
		if timer != nil {
			timer.Stop()
		}
		switch {
		case ctx.Err() != nil:
			return false
		case woke:
			return true
		}
	}
}
