package ladder

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// within reports whether wait is within [step, step*1.2].
func within(wait, step time.Duration) bool {
	return wait >= step && wait <= step+step/5
}

func TestScheduleOfWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New(Bounds{Tries: 5, Total: 10 * time.Minute})
		var total time.Duration
		// All retryable failure kinds follow the same backoff schedule when reset == 0.
		failures := []Failure{Overloaded, Outage, Limited, Unreached, Overloaded}
		for i, step := range []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, time.Minute, time.Minute} {
			failure := failures[i]
			wait, stop := l.Next(failure, 0, time.Now())
			if stop != Going || !within(wait, step) {
				t.Fatalf("step %d (%v): got (%v, %v), want ~%v", i+1, failure, wait, stop, step)
			}
			total += wait
			if l.Tries() != i+1 || l.Waited() != total {
				t.Fatalf("after step %d: tries=%d waited=%v, want %d and %v", i+1, l.Tries(), l.Waited(), i+1, total)
			}
		}
		if wait, stop := l.Next(Overloaded, 0, time.Now()); stop != Spent || wait != 0 {
			t.Fatalf("6th call: got (%v, %v), want (0, Spent)", wait, stop)
		}
		if l.Most() != 5 {
			t.Fatalf("Most() = %d, want 5", l.Most())
		}
	})
}

func TestJitterSpreadsWaits(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 200 {
		wait, stop := New(Bounds{Tries: 1}).Next(Outage, 0, time.Now())
		if stop != Going || !within(wait, 15*time.Second) {
			t.Fatalf("first wait = (%v, %v), want [15s, 18s]", wait, stop)
		}
		seen[wait] = true
	}
	if len(seen) < 2 {
		t.Fatal("all 200 first waits were identical; expected jitter")
	}
}

func TestResetHonoured(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New(Bounds{Tries: 5, Total: 10 * time.Minute})
		if wait, stop := l.Next(Limited, 90*time.Second, time.Now()); stop != Going || wait != 90*time.Second {
			t.Fatalf("90s reset: got (%v, %v), want (90s, Going)", wait, stop)
		}
		if wait, stop := l.Next(Limited, 5*time.Minute, time.Now()); stop != Going || wait != 5*time.Minute {
			t.Fatalf("5m reset: got (%v, %v), want (5m, Going)", wait, stop)
		}
		// Only 3m30s remains in the 10m budget, so a 4m reset returns Late.
		if wait, stop := l.Next(Limited, 4*time.Minute, time.Now()); stop != Late || wait != 0 {
			t.Fatalf("4m reset with 3m30s left: got (%v, %v), want (0, Late)", wait, stop)
		}
		if l.Tries() != 2 || l.Waited() != 6*time.Minute+30*time.Second {
			t.Fatalf("tries=%d waited=%v, want 2 and 6m30s", l.Tries(), l.Waited())
		}
		// Sub-second reset durations clamp up to 1s.
		if wait, stop := New(Bounds{Tries: 1}).Next(Overloaded, 200*time.Millisecond, time.Now()); stop != Going || wait != time.Second {
			t.Fatalf("200ms reset: got (%v, %v), want (1s, Going)", wait, stop)
		}
		// Reset exceeding the Until deadline returns Due.
		limited := New(Bounds{Tries: 5, Until: time.Now().Add(time.Minute)})
		if wait, stop := limited.Next(Limited, 2*time.Minute, time.Now()); stop != Due || wait != 0 {
			t.Fatalf("2m reset with 1m deadline: got (%v, %v), want (0, Due)", wait, stop)
		}
	})
}

func TestTotalShortensAndEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Second wait clamps to the remaining 40s budget.
		l := New(Bounds{Tries: 10, Total: 40 * time.Second})
		first, stop := l.Next(Unreached, 0, time.Now())
		if stop != Going || !within(first, 15*time.Second) {
			t.Fatalf("first wait = (%v, %v)", first, stop)
		}
		second, stop := l.Next(Unreached, 0, time.Now())
		if stop != Going || second != 40*time.Second-first {
			t.Fatalf("second wait = (%v, %v), want (%v, Going)", second, stop, 40*time.Second-first)
		}
		if wait, stop := l.Next(Unreached, 0, time.Now()); stop != Long || wait != 0 || l.Waited() != 40*time.Second {
			t.Fatalf("third wait = (%v, %v) waited=%v, want (0, Long) and 40s", wait, stop, l.Waited())
		}
		// Remaining budget below 5s returns Long immediately.
		short := New(Bounds{Tries: 10, Total: 19 * time.Second})
		if wait, stop := short.Next(Outage, 0, time.Now()); stop != Going || !within(wait, 15*time.Second) {
			t.Fatalf("first wait (19s budget) = (%v, %v)", wait, stop)
		}
		if wait, stop := short.Next(Outage, 0, time.Now()); stop != Long || wait != 0 {
			t.Fatalf("second wait (19s budget) = (%v, %v), want (0, Long)", wait, stop)
		}
	})
}

func TestTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		l := New(Bounds{Tries: 5, Total: 10 * time.Minute, Until: start.Add(40 * time.Second)})
		wait, stop := l.Next(Overloaded, 0, time.Now())
		if stop != Going || !within(wait, 15*time.Second) {
			t.Fatalf("first wait = (%v, %v)", wait, stop)
		}
		time.Sleep(wait)
		next, stop := l.Next(Overloaded, 0, time.Now())
		if stop != Going || next != start.Add(40*time.Second).Sub(time.Now()) {
			t.Fatalf("second wait = (%v, %v), want (%v, Going)", next, stop, start.Add(40*time.Second).Sub(time.Now()))
		}
		time.Sleep(next)
		if wait, stop := l.Next(Overloaded, 0, time.Now()); stop != Due || wait != 0 {
			t.Fatalf("at deadline: got (%v, %v), want (0, Due)", wait, stop)
		}
	})
}

func TestGiveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if wait, stop := New(Bounds{Tries: 5}).Next(Never, 30*time.Second, time.Now()); stop != Refused || wait != 0 {
			t.Fatalf("Never failure: got (%v, %v), want (0, Refused)", wait, stop)
		}
		if wait, stop := New(Bounds{}).Next(Outage, 0, time.Now()); stop != Spent || wait != 0 {
			t.Fatalf("zero Tries: got (%v, %v), want (0, Spent)", wait, stop)
		}
		l := New(Bounds{Tries: 2})
		l.Next(Outage, 0, time.Now())
		l.Next(Outage, 0, time.Now())
		if wait, stop := l.Next(Outage, 0, time.Now()); stop != Spent || wait != 0 || l.Tries() != 2 {
			t.Fatalf("third wait of 2: got (%v, %v) tries=%d, want (0, Spent) and 2", wait, stop, l.Tries())
		}
	})
}

func TestWaitCountsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var told []time.Duration
		whole, err := Wait(context.Background(), 30*time.Second, func(left time.Duration) bool {
			told = append(told, left)
			return true
		})
		if !whole || err != nil {
			t.Fatalf("Wait() = (%v, %v), want (true, nil)", whole, err)
		}
		if took := time.Since(start); took != 30*time.Second {
			t.Fatalf("Wait() elapsed %v, want 30s", took)
		}
		if len(told) != 30 || told[0] != 30*time.Second || told[1] != 29*time.Second || told[29] != time.Second {
			t.Fatalf("ticks = %v, want [30s 29s ... 1s]", told)
		}
	})
}

func TestWaitEndsEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		whole, err := Wait(context.Background(), time.Minute, func(left time.Duration) bool { return left > 50*time.Second })
		if whole || err != nil || time.Since(start) != 10*time.Second {
			t.Fatalf("early stop: (%v, %v) after %v, want (false, nil) at 10s", whole, err, time.Since(start))
		}
		start = time.Now()
		whole, err = Wait(context.Background(), time.Minute, func(time.Duration) bool { return false })
		if whole || err != nil || time.Since(start) != 0 {
			t.Fatalf("immediate stop: (%v, %v) after %v, want (false, nil) at 0s", whole, err, time.Since(start))
		}
	})
}

func TestWaitStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		time.AfterFunc(7*time.Second+500*time.Millisecond, stop)
		start := time.Now()
		ticks := 0
		whole, err := Wait(ctx, time.Minute, func(time.Duration) bool {
			ticks++
			return true
		})
		if whole || err != context.Canceled || time.Since(start) != 7*time.Second+500*time.Millisecond {
			t.Fatalf("canceled Wait(): (%v, %v) after %v, want (false, Canceled) at 7.5s", whole, err, time.Since(start))
		}
		if ticks != 8 {
			t.Fatalf("callback count = %d, want 8", ticks)
		}
	})
}
