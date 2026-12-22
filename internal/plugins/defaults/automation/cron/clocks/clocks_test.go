package clocks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// slot mimics a persisted job schedule and claim record.
type slot struct {
	Next  time.Time `json:"next"`
	Fired time.Time `json:"fired"`
	Claim *Claim    `json:"claim"`
}

// scheduler simulates an independent scheduler process operating on a shared jobs directory.
type scheduler struct {
	dir, by string
	gone    map[string]bool
}

func (s scheduler) read() (slot, error) {
	var st slot
	data, err := os.ReadFile(filepath.Join(s.dir, "jobs.json"))
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(data, &st)
}

func (s scheduler) write(st slot) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.dir, "jobs.json"), data, 0o600)
}

// change updates the test slot file under an exclusive directory lock.
func (s scheduler) change(change func(st *slot) error) error {
	lock := filepath.Join(s.dir, ".jobs.lock")
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer os.Remove(lock)
	st, err := s.read()
	if err != nil {
		return err
	}
	if err := change(&st); err != nil {
		return err
	}
	return s.write(st)
}

// claim attempts to acquire a claim on the next due run, advancing Next past an already-fired occurrence.
func (s scheduler) claim(period time.Duration) (time.Time, bool, error) {
	var at time.Time
	won := false
	err := s.change(func(st *slot) error {
		now := time.Now()
		if st.Claim.Live(now, st.Claim != nil && s.gone[st.Claim.By]) {
			return nil
		}
		var ok bool
		if at, ok = Fire(st.Next, st.Fired, now, false, false); !ok {
			if !st.Next.IsZero() && st.Fired.Equal(st.Next) {
				st.Next = st.Next.Add(period)
			}
			return nil
		}
		st.Claim, won = &Claim{At: now, By: s.by, Occurrence: at}, true
		if !at.IsZero() {
			st.Fired, st.Next = at, at.Add(period)
		}
		return nil
	})
	return at, won, err
}

// must invokes claim and fails the test immediately on I/O errors.
func (s scheduler) must(t *testing.T, period time.Duration) (time.Time, bool) {
	t.Helper()
	at, won, err := s.claim(period)
	if err != nil {
		t.Fatal(err)
	}
	return at, won
}

// release clears the claim owned by s.by after a run finishes.
func (s scheduler) release(t *testing.T) {
	t.Helper()
	if err := s.change(func(st *slot) error {
		if st.Claim != nil && st.Claim.By == s.by {
			st.Claim = nil
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// reschedule updates Next on disk to simulate editing a job's schedule.
func (s scheduler) reschedule(t *testing.T, next time.Time) {
	t.Helper()
	if err := s.change(func(st *slot) error {
		st.Next = next
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTheClockTheSettingPicks(t *testing.T) {
	builtin := Clock{Name: Builtin, Title: "Built in", Inside: true, Runs: true}
	own := Clock{Name: "triggers", Title: "Trigger service", Runs: true}
	here := []Clock{builtin, own}
	// Registered external clock is selected regardless of case or whitespace.
	if chosen, why := Choose(Named(" Triggers "), builtin, Find(here, Named(" Triggers "))); chosen.Name != "triggers" || why != "" {
		t.Fatalf("named clock returned %q, %q", chosen.Name, why)
	}
	// Empty and in-process aliases resolve to the built-in clock.
	for _, name := range []string{"", "builtin", "In-Process", "inprocess"} {
		if chosen, why := Choose(Named(name), builtin, Find(here, Named(name))); !chosen.Inside || why != "" {
			t.Fatalf("%q selected %q, %q", name, chosen.Name, why)
		}
	}
	// Missing, non-scheduling, unavailable, or failing external clocks fall back to built-in with a reason.
	cases := map[string]struct {
		found *Clock
		want  string
	}{
		"missing": {nil, "The scheduler triggers is unavailable"},
		"no run":  {&Clock{Name: "triggers", Title: "Trigger service"}, "The scheduler Trigger service does not schedule jobs itself"},
		"unavailable": {&Clock{Name: "triggers", Runs: true, Lacks: "the trigger service is unreachable"},
			"The trigger service is unreachable. icebath's built-in clock"},
		"stopped": {&Clock{Name: "triggers", Runs: true, Failing: "Its connection closed"}, "stopped: its connection closed."},
	}
	for name, c := range cases {
		chosen, why := Choose("triggers", builtin, c.found)
		if !chosen.Inside || !strings.Contains(why, c.want) || !strings.Contains(why, "built-in clock runs the jobs") {
			t.Fatalf("%s: %q, %q", name, chosen.Name, why)
		}
	}
	if Find(here, Builtin) != nil {
		t.Fatal("builtin clock should not be returned as an external clock")
	}
}

func TestOneFireOfTwoSchedulersOnOneFolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		period := 10 * time.Minute
		due := time.Now().Add(time.Minute)
		if err := (scheduler{dir: dir}).write(slot{Next: due}); err != nil {
			t.Fatal(err)
		}
		a := scheduler{dir: dir, by: Claimant("box", 101, "a1"), gone: map[string]bool{}}
		b := scheduler{dir: dir, by: Claimant("box", 202, "b2"), gone: map[string]bool{}}
		time.Sleep(time.Minute)
		// Two schedulers race for the same occurrence: exactly one wins.
		var mu sync.Mutex
		won := map[string]time.Time{}
		var failed []error
		var wg sync.WaitGroup
		for _, s := range []scheduler{a, b} {
			wg.Go(func() {
				at, ok, err := s.claim(period)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failed = append(failed, err)
				}
				if ok {
					won[s.by] = at
				}
			})
		}
		wg.Wait()
		if len(failed) > 0 {
			t.Fatal(failed)
		}
		if len(won) != 1 {
			t.Fatalf("%d schedulers won claim, want 1: %v", len(won), won)
		}
		for _, at := range won {
			if !at.Equal(due) {
				t.Fatalf("claimed occurrence %v, want %v", at, due)
			}
		}
		// Re-scheduling an already-fired occurrence advances Next instead of firing twice.
		a.release(t)
		b.release(t)
		b.reschedule(t, due)
		if _, ok := b.must(t, period); ok {
			t.Fatal("already-fired occurrence was claimed again")
		}
		// The next scheduled occurrence fires once at its scheduled time.
		time.Sleep(period)
		if at, ok := b.must(t, period); !ok || !at.Equal(due.Add(period)) {
			t.Fatalf("next occurrence: %v, %v", at, ok)
		}
		if _, ok := a.must(t, period); ok {
			t.Fatal("second scheduler claimed while first claim was active")
		}
		// Fires earlier than Skew before Next do not claim an occurrence.
		b.release(t)
		if at, ok := a.must(t, period); !ok || !at.IsZero() {
			t.Fatalf("early fire: %v, %v; want zero occurrence", at, ok)
		}
		// Manual and forced fires omit occurrences, and a zero Next only fires manually or when forced.
		if at, ok := Fire(time.Now(), time.Time{}, time.Now(), false, true); !ok || !at.IsZero() {
			t.Fatal("manual fire stamped an occurrence")
		}
		if at, ok := Fire(time.Now(), time.Time{}, time.Now(), true, false); !ok || !at.IsZero() {
			t.Fatal("forced fire stamped an occurrence")
		}
		if _, ok := Fire(time.Time{}, time.Time{}, time.Now(), false, false); ok {
			t.Fatal("unscheduled job fired automatically")
		}
	})
}

func TestAClaimWhoseOwnerDied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		period := time.Hour
		start := time.Now()
		if err := (scheduler{dir: dir}).write(slot{Next: start}); err != nil {
			t.Fatal(err)
		}
		a := scheduler{dir: dir, by: Claimant("box", 101, "a1"), gone: map[string]bool{}}
		if _, ok := a.must(t, period); !ok {
			t.Fatal("initial claim failed")
		}
		// Live process claims block takeover until Life expires.
		b := scheduler{dir: dir, by: Claimant("box", 202, "b2"), gone: map[string]bool{}}
		b.reschedule(t, start.Add(30*time.Second))
		if _, ok := b.must(t, period); ok {
			t.Fatal("took over an active claim")
		}
		time.Sleep(Life - time.Second)
		if _, ok := b.must(t, period); ok {
			t.Fatal("took over claim before TTL expired")
		}
		time.Sleep(time.Second)
		if at, ok := b.must(t, period); !ok || !at.Equal(start.Add(30*time.Second)) {
			t.Fatalf("expired claim was not taken over: %v, %v", at, ok)
		}
		// Claims from a dead process can be taken over immediately.
		b.reschedule(t, time.Now().Add(30*time.Second))
		host, pid, ok := Owner(b.by)
		if !ok || host != "box" || pid != 202 {
			t.Fatalf("Owner(%q) = %q %d %v", b.by, host, pid, ok)
		}
		c := scheduler{dir: dir, by: Claimant("box", 303, "c3"), gone: map[string]bool{b.by: true}}
		if _, ok := c.must(t, period); !ok {
			t.Fatal("dead process claim blocked takeover")
		}
		if _, _, ok := Owner("someone"); ok {
			t.Fatal("malformed claimant returned an owner")
		}
		if (*Claim)(nil).Live(time.Now(), false) {
			t.Fatal("nil claim reported as live")
		}
	})
}

func TestMisfireInsideAndOutsideTheGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		due := time.Now()
		grace := 10 * time.Minute
		time.Sleep(grace - time.Second)
		if Misfired(due, time.Now(), grace, true) {
			t.Fatal("fired before grace window elapsed")
		}
		time.Sleep(time.Second)
		if !Misfired(due, time.Now(), grace, true) {
			t.Fatal("did not fire after grace window elapsed")
		}
		if Misfired(due, time.Now(), 0, true) || Misfired(time.Time{}, time.Now(), grace, true) {
			t.Fatal("zero grace or zero Next triggered misfire")
		}
		// One-time jobs only trigger misfire within Once (2 minutes).
		once := time.Now()
		time.Sleep(90 * time.Second)
		if !Misfired(once, time.Now(), time.Minute, false) {
			t.Fatal("one-time job 90s late past 1m grace did not trigger misfire")
		}
		time.Sleep(31 * time.Second)
		if Misfired(once, time.Now(), time.Minute, false) || Misfired(due, time.Now(), grace, false) {
			t.Fatal("one-time job more than 2m late triggered misfire")
		}
	})
}

func TestAJobChangedWhileTheOutsideClockHoldsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		period := time.Hour
		due := time.Now()
		if err := (scheduler{dir: dir}).write(slot{Next: due}); err != nil {
			t.Fatal(err)
		}
		outside := scheduler{dir: dir, by: Claimant("box", 101, "o1"), gone: map[string]bool{}}
		inside := scheduler{dir: dir, by: Claimant("box", 202, "i2"), gone: map[string]bool{}}
		if _, ok := outside.must(t, period); !ok {
			t.Fatal("external claim failed")
		}
		// Editing Next while claimed preserves both the claim and Fired timestamp.
		inside.reschedule(t, due)
		if _, ok := inside.must(t, period); ok {
			t.Fatal("claimed job was fired concurrently")
		}
		outside.release(t)
		if _, ok := inside.must(t, period); ok {
			t.Fatal("already-fired occurrence fired again after release")
		}
		st, err := inside.read()
		if err != nil {
			t.Fatal(err)
		}
		if !st.Next.After(due) || !st.Fired.Equal(due) {
			t.Fatalf("after edit: next=%v fired=%v; want next past %v", st.Next, st.Fired, due)
		}
	})
}

func TestTheTickerKeepsItsRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		period := time.Minute
		for failures, want := range map[int]time.Duration{0: time.Minute, 1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute,
			5: 15 * time.Minute, 40: 15 * time.Minute} {
			if got := Wait(period, failures); got != want {
				t.Fatalf("%d failures: wait %v, want %v", failures, got, want)
			}
		}
		// Short ticks keep fixed-rate alignment, and overruns reset from current time.
		last := time.Now()
		time.Sleep(20 * time.Second)
		if next := Next(last, time.Now(), period); !next.Equal(last.Add(period)) {
			t.Fatalf("next tick %v after short tick, want %v", next.Sub(last), period)
		}
		time.Sleep(3 * time.Minute)
		if next := Next(last, time.Now(), period); !next.Equal(time.Now().Add(period)) {
			t.Fatalf("next tick after overrun is %v from now, want %v", time.Until(next), period)
		}
		if !Exhausted(syscall.EMFILE) || !Exhausted(fmt.Errorf("open jobs.json: %w", syscall.ENFILE)) ||
			!Exhausted(errors.New("open x: too many open files")) || Exhausted(errors.New("no such file")) || Exhausted(nil) {
			t.Fatal("Exhausted classification mismatch")
		}
	})
}
