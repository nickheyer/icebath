package ladder

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// Whether a wait of the schedule is its step, at most a fifth longer
func within(wait, step time.Duration) bool {
	return wait >= step && wait <= step+step/5
}

func TestScheduleOfWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New(Bounds{Tries: 5, Total: 10 * time.Minute})
		var total time.Duration
		// Each kind that is waited out, a rate limit with no reset among them, takes the same schedule
		failures := []Failure{Overloaded, Outage, Limited, Unreached, Overloaded}
		for i, step := range []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, time.Minute, time.Minute} {
			failure := failures[i]
			wait, stop := l.Next(failure, 0, time.Now())
			if stop != Going || !within(wait, step) {
				t.Fatalf("wait %d after %v: %v, %v; want about %v", i+1, failure, wait, stop, step)
			}
			total += wait
			if l.Tries() != i+1 || l.Waited() != total {
				t.Fatalf("after wait %d: %d tries, %v waited; want %d, %v", i+1, l.Tries(), l.Waited(), i+1, total)
			}
		}
		if wait, stop := l.Next(Overloaded, 0, time.Now()); stop != Spent || wait != 0 {
			t.Fatalf("sixth wait: %v, %v; want the ladder spent", wait, stop)
		}
		if l.Most() != 5 {
			t.Fatalf("most waits %d, want 5", l.Most())
		}
	})
}

func TestJitterSpreadsWaits(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 200 {
		wait, stop := New(Bounds{Tries: 1}).Next(Outage, 0, time.Now())
		if stop != Going || !within(wait, 15*time.Second) {
			t.Fatalf("first wait %v, %v; want 15 s to 18 s", wait, stop)
		}
		seen[wait] = true
	}
	if len(seen) < 2 {
		t.Fatal("every first wait was the same length, so nothing spread the requests of many sessions apart")
	}
}

func TestResetHonoured(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New(Bounds{Tries: 5, Total: 10 * time.Minute})
		if wait, stop := l.Next(Limited, 90*time.Second, time.Now()); stop != Going || wait != 90*time.Second {
			t.Fatalf("a reset of 90 s: %v, %v; want the whole 90 s", wait, stop)
		}
		if wait, stop := l.Next(Limited, 5*time.Minute, time.Now()); stop != Going || wait != 5*time.Minute {
			t.Fatalf("a reset of 5 min: %v, %v; want the whole 5 min, past any wait of the schedule", wait, stop)
		}
		// 3 min 30 s are left of the 10 min, so a limit that lifts in 4 min stops the ladder at once
		if wait, stop := l.Next(Limited, 4*time.Minute, time.Now()); stop != Late || wait != 0 {
			t.Fatalf("a reset of 4 min with 3 min 30 s left: %v, %v; want the ladder to stop as late", wait, stop)
		}
		if l.Tries() != 2 || l.Waited() != 6*time.Minute+30*time.Second {
			t.Fatalf("%d tries, %v waited; want 2, 6 min 30 s", l.Tries(), l.Waited())
		}
		// A reset under a second is waited a second
		if wait, stop := New(Bounds{Tries: 1}).Next(Overloaded, 200*time.Millisecond, time.Now()); stop != Going || wait != time.Second {
			t.Fatalf("a reset of 200 ms: %v, %v; want a second", wait, stop)
		}
		// A reset past the time limit of the work stops the ladder
		limited := New(Bounds{Tries: 5, Until: time.Now().Add(time.Minute)})
		if wait, stop := limited.Next(Limited, 2*time.Minute, time.Now()); stop != Due || wait != 0 {
			t.Fatalf("a reset of 2 min with 1 min to the time limit: %v, %v; want the ladder to stop as due", wait, stop)
		}
	})
}

func TestTotalShortensAndEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The second wait, 30 s to 36 s, is longer than the 22 s to 25 s left of 40 s, so it is shortened to them
		l := New(Bounds{Tries: 10, Total: 40 * time.Second})
		first, stop := l.Next(Unreached, 0, time.Now())
		if stop != Going || !within(first, 15*time.Second) {
			t.Fatalf("first wait %v, %v", first, stop)
		}
		second, stop := l.Next(Unreached, 0, time.Now())
		if stop != Going || second != 40*time.Second-first {
			t.Fatalf("second wait %v, %v; want what is left of 40 s, %v", second, stop, 40*time.Second-first)
		}
		if wait, stop := l.Next(Unreached, 0, time.Now()); stop != Long || wait != 0 || l.Waited() != 40*time.Second {
			t.Fatalf("third wait %v, %v after %v; want the 40 s in all spent", wait, stop, l.Waited())
		}
		// Less than 5 s left is no wait worth taking
		short := New(Bounds{Tries: 10, Total: 19 * time.Second})
		if wait, stop := short.Next(Outage, 0, time.Now()); stop != Going || !within(wait, 15*time.Second) {
			t.Fatalf("first wait of 19 s in all: %v, %v", wait, stop)
		}
		if wait, stop := short.Next(Outage, 0, time.Now()); stop != Long || wait != 0 {
			t.Fatalf("second wait of 19 s in all: %v, %v; want the wait in all spent", wait, stop)
		}
	})
}

func TestTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		l := New(Bounds{Tries: 5, Total: 10 * time.Minute, Until: start.Add(40 * time.Second)})
		wait, stop := l.Next(Overloaded, 0, time.Now())
		if stop != Going || !within(wait, 15*time.Second) {
			t.Fatalf("first wait %v, %v", wait, stop)
		}
		time.Sleep(wait)
		next, stop := l.Next(Overloaded, 0, time.Now())
		if stop != Going || next != start.Add(40*time.Second).Sub(time.Now()) {
			t.Fatalf("second wait %v, %v; want it shortened to the time limit, %v", next, stop, start.Add(40*time.Second).Sub(time.Now()))
		}
		time.Sleep(next)
		if wait, stop := l.Next(Overloaded, 0, time.Now()); stop != Due || wait != 0 {
			t.Fatalf("at the time limit: %v, %v; want the ladder to stop as due", wait, stop)
		}
	})
}

func TestGiveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if wait, stop := New(Bounds{Tries: 5}).Next(Never, 30*time.Second, time.Now()); stop != Refused || wait != 0 {
			t.Fatalf("a failure waiting never mends: %v, %v; want it refused", wait, stop)
		}
		if wait, stop := New(Bounds{}).Next(Outage, 0, time.Now()); stop != Spent || wait != 0 {
			t.Fatalf("no waits allowed: %v, %v; want the ladder spent at once", wait, stop)
		}
		l := New(Bounds{Tries: 2})
		l.Next(Outage, 0, time.Now())
		l.Next(Outage, 0, time.Now())
		if wait, stop := l.Next(Outage, 0, time.Now()); stop != Spent || wait != 0 || l.Tries() != 2 {
			t.Fatalf("third wait of two: %v, %v, %d tries; want the ladder spent after 2", wait, stop, l.Tries())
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
			t.Fatalf("wait ended %v, %v; want it whole", whole, err)
		}
		if took := time.Since(start); took != 30*time.Second {
			t.Fatalf("the wait took %v, want 30 s", took)
		}
		if len(told) != 30 || told[0] != 30*time.Second || told[1] != 29*time.Second || told[29] != time.Second {
			t.Fatalf("told %v; want 30 s, 29 s, ... 1 s", told)
		}
	})
}

func TestWaitEndsEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		whole, err := Wait(context.Background(), time.Minute, func(left time.Duration) bool { return left > 50*time.Second })
		if whole || err != nil || time.Since(start) != 10*time.Second {
			t.Fatalf("cut wait: %v, %v after %v; want it cut at 10 s", whole, err, time.Since(start))
		}
		start = time.Now()
		whole, err = Wait(context.Background(), time.Minute, func(time.Duration) bool { return false })
		if whole || err != nil || time.Since(start) != 0 {
			t.Fatalf("wait refused at once: %v, %v after %v", whole, err, time.Since(start))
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
			t.Fatalf("stopped wait: %v, %v after %v; want it stopped at 7.5 s", whole, err, time.Since(start))
		}
		if ticks != 8 {
			t.Fatalf("told %d times, want 8: at the start and each of 7 seconds", ticks)
		}
	})
}
