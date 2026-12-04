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

// The fire of one job as the jobs file of a folder keeps it
type slot struct {
	Next  time.Time `json:"next"`
	Fired time.Time `json:"fired"`
	Claim *Claim    `json:"claim"`
}

// One scheduler on a folder of jobs: what its claims are made by, and the processes it knows to have ended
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

// Changes the job in the folder under the folder's lock, as the scheduler's store does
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

// Claims the next fire of the job as the scheduler's store does: refused while a live claim holds it, otherwise as Fire says, an occurrence
// fired already moving the next run past it. The occurrence it fires and whether it won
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

// Claims as claim does from the test's goroutine, failing the test where the folder could not be read
func (s scheduler) must(t *testing.T, period time.Duration) (time.Time, bool) {
	t.Helper()
	at, won, err := s.claim(period)
	if err != nil {
		t.Fatal(err)
	}
	return at, won
}

// Lets go of the claim once the run of its fire ended, as the run's end does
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

// Sets the job's next run, as an edit of its schedule does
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
	// The test's own clock registered beside the built-in one is chosen by the setting, in any case and spacing
	if chosen, why := Choose(Named(" Triggers "), builtin, Find(here, Named(" Triggers "))); chosen.Name != "triggers" || why != "" {
		t.Fatalf("the named clock: %q, %q", chosen.Name, why)
	}
	// The built-in one under every name alpha takes for it
	for _, name := range []string{"", "builtin", "In-Process", "inprocess"} {
		if chosen, why := Choose(Named(name), builtin, Find(here, Named(name))); !chosen.Inside || why != "" {
			t.Fatalf("%q chose %q, %q", name, chosen.Name, why)
		}
	}
	// A clock that is not here, decides nothing, is not available or stopped falls back to the built-in, saying why in words
	cases := map[string]struct {
		found *Clock
		want  string
	}{
		"missing": {nil, "The scheduler triggers is not available"},
		"no run":  {&Clock{Name: "triggers", Title: "Trigger service"}, "The scheduler Trigger service does not schedule jobs itself"},
		"unavailable": {&Clock{Name: "triggers", Runs: true, Lacks: "the trigger service can't be reached"},
			"The trigger service can't be reached. icebath's built-in clock"},
		"stopped": {&Clock{Name: "triggers", Runs: true, Failing: "Its connection closed"}, "stopped: its connection closed."},
	}
	for name, c := range cases {
		chosen, why := Choose("triggers", builtin, c.found)
		if !chosen.Inside || !strings.Contains(why, c.want) || !strings.Contains(why, "built-in clock runs the jobs") {
			t.Fatalf("%s: %q, %q", name, chosen.Name, why)
		}
	}
	if Find(here, Builtin) != nil {
		t.Fatal("the built-in clock was found as an outside one")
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
		// Both claim the occurrence at once: one wins it, the other is refused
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
			t.Fatalf("%d schedulers won the fire, want 1: %v", len(won), won)
		}
		for _, at := range won {
			if !at.Equal(due) {
				t.Fatalf("the fire claimed %v, want the occurrence %v", at, due)
			}
		}
		// The run ended: the outside clock firing that occurrence again is refused, and the next run moves past it
		a.release(t)
		b.release(t)
		b.reschedule(t, due)
		if _, ok := b.must(t, period); ok {
			t.Fatal("an occurrence fired already was fired again")
		}
		// The next occurrence fires once, at its time
		time.Sleep(period)
		if at, ok := b.must(t, period); !ok || !at.Equal(due.Add(period)) {
			t.Fatalf("the next occurrence: %v, %v", at, ok)
		}
		if _, ok := a.must(t, period); ok {
			t.Fatal("the other scheduler fired the occurrence its claim holds")
		}
		// A fire a minute or more early fires off its time, owning no occurrence and leaving the schedule as it is
		b.release(t)
		if at, ok := a.must(t, period); !ok || !at.IsZero() {
			t.Fatalf("an early fire: %v, %v; want one off its time", at, ok)
		}
		// By hand and forced, no occurrence. A job with no next run only by hand
		if at, ok := Fire(time.Now(), time.Time{}, time.Now(), false, true); !ok || !at.IsZero() {
			t.Fatal("a fire by hand stamped an occurrence")
		}
		if at, ok := Fire(time.Now(), time.Time{}, time.Now(), true, false); !ok || !at.IsZero() {
			t.Fatal("a forced fire stamped an occurrence")
		}
		if _, ok := Fire(time.Time{}, time.Time{}, time.Now(), false, false); ok {
			t.Fatal("a job with no next run was fired by its clock")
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
			t.Fatal("the first claim lost")
		}
		// Another occurrence comes due while the claim holds the job: its process lives, so the claim holds its whole life, then is taken
		// over
		b := scheduler{dir: dir, by: Claimant("box", 202, "b2"), gone: map[string]bool{}}
		b.reschedule(t, start.Add(30*time.Second))
		if _, ok := b.must(t, period); ok {
			t.Fatal("a live claim was taken")
		}
		time.Sleep(Life - time.Second)
		if _, ok := b.must(t, period); ok {
			t.Fatal("a claim was taken before its life ended")
		}
		time.Sleep(time.Second)
		if at, ok := b.must(t, period); !ok || !at.Equal(start.Add(30*time.Second)) {
			t.Fatalf("a claim whose life ended was not taken over: %v, %v", at, ok)
		}
		// A fresh claim of a process that ended is taken over at once
		b.reschedule(t, time.Now().Add(30*time.Second))
		host, pid, ok := Owner(b.by)
		if !ok || host != "box" || pid != 202 {
			t.Fatalf("owner of %q: %q %d %v", b.by, host, pid, ok)
		}
		c := scheduler{dir: dir, by: Claimant("box", 303, "c3"), gone: map[string]bool{b.by: true}}
		if _, ok := c.must(t, period); !ok {
			t.Fatal("the fresh claim of a process that ended held its fire")
		}
		if _, _, ok := Owner("someone"); ok {
			t.Fatal("a claim naming no process had an owner")
		}
		if (*Claim)(nil).Live(time.Now(), false) {
			t.Fatal("no claim held a fire")
		}
	})
}

func TestMisfireInsideAndOutsideTheGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		due := time.Now()
		grace := 10 * time.Minute
		time.Sleep(grace - time.Second)
		if Misfired(due, time.Now(), grace, true) {
			t.Fatal("a run inside the grace was fired here")
		}
		time.Sleep(time.Second)
		if !Misfired(due, time.Now(), grace, true) {
			t.Fatal("a run at the grace was not fired here")
		}
		if Misfired(due, time.Now(), 0, true) || Misfired(time.Time{}, time.Now(), grace, true) {
			t.Fatal("a grace of zero, or no next run, fired a run")
		}
		// A job that runs once: only while no more than two minutes late
		once := time.Now()
		time.Sleep(90 * time.Second)
		if !Misfired(once, time.Now(), time.Minute, false) {
			t.Fatal("a one-time job 90 s late past a grace of 1 min was not fired")
		}
		time.Sleep(31 * time.Second)
		if Misfired(once, time.Now(), time.Minute, false) || Misfired(due, time.Now(), grace, false) {
			t.Fatal("a one-time job more than 2 min late was fired")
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
			t.Fatal("the outside clock's claim lost")
		}
		// The job is edited while the claim holds it: its claim and the occurrence fired stay, its next run is what the edit gives
		inside.reschedule(t, due)
		if _, ok := inside.must(t, period); ok {
			t.Fatal("a changed job held by a claim was fired again")
		}
		outside.release(t)
		if _, ok := inside.must(t, period); ok {
			t.Fatal("the changed job's occurrence fired already was fired again")
		}
		st, err := inside.read()
		if err != nil {
			t.Fatal(err)
		}
		if !st.Next.After(due) || !st.Fired.Equal(due) {
			t.Fatalf("after the edit: next %v, fired %v; want the next run past the occurrence fired", st.Next, st.Fired)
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
		// A tick that takes 20 s does not push the next one later. One that runs past it starts the rate again from now
		last := time.Now()
		time.Sleep(20 * time.Second)
		if next := Next(last, time.Now(), period); !next.Equal(last.Add(period)) {
			t.Fatalf("next tick %v after a short tick, want %v", next.Sub(last), period)
		}
		time.Sleep(3 * time.Minute)
		if next := Next(last, time.Now(), period); !next.Equal(time.Now().Add(period)) {
			t.Fatalf("next tick after an overrun is %v from now, want %v", time.Until(next), period)
		}
		if !Exhausted(syscall.EMFILE) || !Exhausted(fmt.Errorf("open jobs.json: %w", syscall.ENFILE)) ||
			!Exhausted(errors.New("open x: too many open files")) || Exhausted(errors.New("no such file")) || Exhausted(nil) {
			t.Fatal("the open files running out was read wrong")
		}
	})
}
