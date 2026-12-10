package server

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// testClock is a manual test clock that triggers timers and WithTimeout contexts only when advanced, and armed signals new timer registrations.
type testClock struct {
	mu      sync.Mutex
	now     time.Time
	pending []*testTimer
	// Closed and replaced whenever a new timer is registered.
	armed chan struct{}
}

// testTimer represents a scheduled timer callback on testClock.
type testTimer struct {
	at   time.Time
	d    time.Duration
	fire func(now time.Time)
}

// clocked installs a testClock on rig.a before compression runs.
func clocked(rig *ledgerRig) *testClock {
	clock := &testClock{now: time.Now(), armed: make(chan struct{})}
	rig.a.clock = clock
	return clock
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// set schedules fire after d (or immediately if d <= 0) and returns a cancel func reporting whether it had not yet fired.
func (c *testClock) set(d time.Duration, fire func(now time.Time)) func() bool {
	c.mu.Lock()
	if d <= 0 {
		now := c.now
		c.mu.Unlock()
		fire(now)
		return func() bool { return false }
	}
	timer := &testTimer{at: c.now.Add(d), d: d, fire: fire}
	c.pending = append(c.pending, timer)
	close(c.armed)
	c.armed = make(chan struct{})
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		i := slices.Index(c.pending, timer)
		if i < 0 {
			return false
		}
		c.pending = slices.Delete(c.pending, i, i+1)
		return true
	}
}

func (c *testClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	fire := make(chan time.Time, 1)
	return fire, c.set(d, func(now time.Time) { fire <- now })
}

func (c *testClock) WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	bounded, cancel := context.WithCancelCause(ctx)
	stop := c.set(d, func(time.Time) { cancel(context.DeadlineExceeded) })
	return timedOut{bounded}, func() {
		stop()
		cancel(context.Canceled)
	}
}

// timedOut wraps a canceled context to report context.DeadlineExceeded when caused by deadline expiration.
type timedOut struct{ context.Context }

func (c timedOut) Err() error {
	err := c.Context.Err()
	if err != nil && context.Cause(c.Context) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}
	return err
}

// awaits blocks until a pending timer with duration d is registered, failing after watchWait.
func (c *testClock) awaits(t *testing.T, d time.Duration) {
	t.Helper()
	deadline := time.After(watchWait)
	for {
		c.mu.Lock()
		set := slices.ContainsFunc(c.pending, func(timer *testTimer) bool { return timer.d == d })
		armed := c.armed
		c.mu.Unlock()
		if set {
			return
		}
		select {
		case <-armed:
		case <-deadline:
			t.Fatalf("no timer registered for %s on testClock", d)
		}
	}
}

// advance moves the clock forward by d and fires all due timers in chronological order.
func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var due []*testTimer
	c.pending = slices.DeleteFunc(c.pending, func(timer *testTimer) bool {
		if timer.at.After(now) {
			return false
		}
		due = append(due, timer)
		return true
	})
	c.mu.Unlock()
	slices.SortStableFunc(due, func(a, b *testTimer) int { return a.at.Compare(b.at) })
	for _, timer := range due {
		timer.fire(now)
	}
}

// passes waits for a timer of duration d and advances the clock by d.
func (c *testClock) passes(t *testing.T, d time.Duration) {
	t.Helper()
	c.awaits(t, d)
	c.advance(d)
}

// overruns advances past the total ceiling and the subsequent cancellation grace period.
func (c *testClock) overruns(t *testing.T, ceiling time.Duration) {
	t.Helper()
	c.passes(t, ceiling)
	c.passes(t, min(cancelGrace, ceiling))
}
