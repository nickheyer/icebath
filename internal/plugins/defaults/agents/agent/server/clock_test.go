package server

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// testClock is a clock of the test's own that stands still until the test moves it: a timer fires, and a context of WithTimeout ends, once
// the test moved the clock up to it. Each timer set is told on armed, so a test waits for the watchdog to wait before it moves the clock
type testClock struct {
	mu      sync.Mutex
	now     time.Time
	pending []*testTimer
	// Closed and made again each time a timer is set
	armed chan struct{}
}

// One timer of the test's clock: when it fires, the length it was set for, and what it does then
type testTimer struct {
	at   time.Time
	d    time.Duration
	fire func(now time.Time)
}

// clocked gives the rig's agent a clock of the test's own, from now on, and returns it. Called before the agent compresses anything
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

// set runs fire once the clock moved d past now, at once for a d that is not above zero. What it returns takes the timer off before it
// fires, reporting whether it had not fired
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

// timedOut is a context of WithTimeout of the test's clock, which ends with context.DeadlineExceeded at its deadline as one of
// context.WithTimeout does
type timedOut struct{ context.Context }

func (c timedOut) Err() error {
	err := c.Context.Err()
	if err != nil && context.Cause(c.Context) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}
	return err
}

// awaits waits until a timer of d is set on the clock and has not fired, failing the test when none is within watchWait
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
			t.Fatalf("nothing waited %s on the test's clock", d)
		}
	}
}

// advance moves the clock on by d and fires every timer due by then, the earliest first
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

// passes is the step of the test in which d passes for what waits d on the clock: it waits until a timer of d is set, then moves the clock on
// by d
func (c *testClock) passes(t *testing.T, d time.Duration) {
	t.Helper()
	c.awaits(t, d)
	c.advance(d)
}

// overruns is the step of the test in which a try runs past its total ceiling and the grace the watchdog then gives it to return
func (c *testClock) overruns(t *testing.T, ceiling time.Duration) {
	t.Helper()
	c.passes(t, ceiling)
	c.passes(t, min(cancelGrace, ceiling))
}
