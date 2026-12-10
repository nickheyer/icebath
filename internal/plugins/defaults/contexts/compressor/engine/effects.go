package engine

import (
	"cmp"
	"context"
	"time"
)

// storeWait is the maximum duration for a single store read or write while the engine mutex is released.
const storeWait = 30 * time.Second

// limits configures timeouts and backoffs for a compressor instance.
type limits struct {
	// store is the timeout for a single store read or write.
	store time.Duration
	// pass is the default timeout for awaiting a background prepared summary.
	pass time.Duration
	// backoff is the wait after a failed background pass before starting another.
	backoff time.Duration
}

// defaultLimits returns the default compressor timeout and backoff limits.
func defaultLimits() limits {
	return limits{store: storeWait, pass: failureCooldown, backoff: failedPassBackoff}
}

// bounds returns c.limits with zero fields populated from defaultLimits.
func (c *compressor) bounds() limits {
	given, base := c.limits, defaultLimits()
	return limits{store: cmp.Or(given.store, base.store), pass: cmp.Or(given.pass, base.pass), backoff: cmp.Or(given.backoff, base.backoff)}
}

// durable identifies persisted compressor state fields so concurrent store reads do not overwrite newer local updates.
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

// effect represents a queued store mutation and its completion signal.
type effect struct {
	run  func(ctx context.Context)
	done chan struct{}
}

// queue enqueues a store mutation to run in FIFO order after the mutex is released. Caller must hold c.mu.
func (c *compressor) queue(run func(ctx context.Context)) {
	c.effects = append(c.effects, &effect{run: run, done: make(chan struct{})})
}

// touch increments modification counters for the given durable keys. Caller must hold c.mu.
func (c *compressor) touch(keys ...durable) {
	for _, key := range keys {
		c.changed[key]++
	}
}

// flush executes all queued store mutations in order without holding c.mu, using context.WithoutCancel bounded by storeWait.
// If another goroutine is already draining, flush waits for the last queued effect or ctx cancellation.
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

// detached returns a background context bounded by the store timeout for lifecycle hooks without a caller context.
func (c *compressor) detached() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), c.bounds().store)
}

// say queues a deduplicated user notification for delivery after c.mu is released. Caller must hold c.mu.
func (c *compressor) say(text string) {
	if text == c.told {
		return
	}
	c.told = text
	c.notices = append(c.notices, text)
}

// deliver sends queued user notifications via c.notify without holding c.mu.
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

// owns reports whether ctx is active and gen matches the current attempt generation. Caller must hold c.mu.
func (c *compressor) owns(ctx context.Context, gen uint64) bool {
	return ctx.Err() == nil && c.attempt == gen
}

// lost returns the cancellation error for an attempt that lost ownership of the engine.
func lost(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return superseded{}
}

// superseded is returned when a newer compression attempt takes over; it matches context.Canceled via errors.Is.
type superseded struct{}

func (superseded) Error() string {
	return "Summary cancelled because a newer compression attempt started for this session."
}

func (superseded) Is(target error) bool { return target == context.Canceled }
