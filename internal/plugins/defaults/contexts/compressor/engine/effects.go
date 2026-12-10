package engine

import (
	"cmp"
	"context"
	"time"
)

// Longest one write or read of the session's store may take once the engine let go of its lock for it
const storeWait = 30 * time.Second

// Bounds of the waits of a compressor, which its kind sets
type limits struct {
	// Longest one write or read of the session's store may take once the engine let go of its lock for it
	store time.Duration
	// Longest a compaction waits on the background summary that covers it when the summary task sets no time limit of its own
	pass time.Duration
	// Wait after a background summary failed before another starts
	backoff time.Duration
}

// defaultLimits returns the bounds of the compressor its kind makes
func defaultLimits() limits {
	return limits{store: storeWait, pass: failureCooldown, backoff: failedPassBackoff}
}

// bounds returns the bounds of the compressor's waits, the default for each one its kind left zero
func (c *compressor) bounds() limits {
	given, base := c.limits, defaultLimits()
	return limits{store: cmp.Or(given.store, base.store), pass: cmp.Or(given.pass, base.pass), backoff: cmp.Or(given.backoff, base.backoff)}
}

// Values of the compressor that the session keeps in the store. Each local change of one is counted, so a value read back from the store
// never overwrites a change made here while the read ran
type durable int

const (
	keptFallback durable = iota
	keptIneffective
	keptOverload
	keptRecovery
	keptCooldown
	keptProbe
	keptRunway
	durables
)

// One write of the session's store the compressor queued, closed once it ran
type effect struct {
	run  func(ctx context.Context)
	done chan struct{}
}

// queue adds a write of the store, run in the order queued once the lock is let go. Called with the lock held
func (c *compressor) queue(run func(ctx context.Context)) {
	c.effects = append(c.effects, &effect{run: run, done: make(chan struct{})})
}

// touch counts a local change of a value the session keeps in the store. Called with the lock held
func (c *compressor) touch(keys ...durable) {
	for _, key := range keys {
		c.changed[key]++
	}
}

// flush runs the store writes queued so far, in the order they were queued and never under the lock, and returns once they ran or ctx
// ended. The writes outlive a stop of ctx, each bounded by storeWait, as what the session keeps must land whatever stopped. A flush that
// finds another one running leaves the writes to it and waits for the last of them. Called without the lock
func (c *compressor) flush(ctx context.Context) {
	c.mu.Lock()
	if len(c.effects) == 0 {
		c.mu.Unlock()
		return
	}
	if c.draining {
		last := c.effects[len(c.effects)-1]
		c.mu.Unlock()
		select {
		case <-last.done:
		case <-ctx.Done():
		}
		return
	}
	c.draining = true
	base, wait := context.WithoutCancel(ctx), c.bounds().store
	for len(c.effects) > 0 {
		e := c.effects[0]
		c.effects[0] = nil
		c.effects = c.effects[1:]
		c.mu.Unlock()
		bounded, cancel := context.WithTimeout(base, wait)
		e.run(bounded)
		cancel()
		close(e.done)
		c.mu.Lock()
	}
	c.draining = false
	c.mu.Unlock()
}

// detached returns the context of the store work of a method the engine's contract gives no context: nothing a caller stops ends it, and
// the store wait bounds it
func (c *compressor) detached() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), c.bounds().store)
}

// say tells the user once per text, once the lock is let go. Called with the lock held
func (c *compressor) say(text string) {
	if text == c.told {
		return
	}
	c.told = text
	c.notices = append(c.notices, text)
}

// deliver tells the user the notices queued so far. Called without the lock
func (c *compressor) deliver() {
	c.mu.Lock()
	notices, notify := c.notices, c.notify
	c.notices = nil
	c.mu.Unlock()
	if notify == nil {
		return
	}
	for _, text := range notices {
		notify(text)
	}
}

// owns reports whether the compression attempt of the generation still owns the engine: its context goes on and no later attempt claimed
// the engine. An attempt that lost it writes nothing more. Called with the lock held
func (c *compressor) owns(ctx context.Context, gen uint64) bool {
	return ctx.Err() == nil && c.attempt == gen
}

// lost returns the error of an attempt that lost the engine: the end of its context, or the later attempt that took its place
func lost(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return superseded{}
}

// superseded ends a compression attempt that a later one took the place of, a cancellation as errors.Is reads it
type superseded struct{}

func (superseded) Error() string {
	return "The summary was given up, because a later summary of the session took its place."
}

func (superseded) Is(target error) bool { return target == context.Canceled }
