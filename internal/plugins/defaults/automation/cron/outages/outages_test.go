package outages

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRetryOfAnUnreachableModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		daily := start.Add(24 * time.Hour)
		// Each unreachable failure advances through the 5m, 15m, and 30m retry rungs.
		var retry *Retry
		for i, wait := range Rungs {
			now := time.Now()
			next, ended := Plan(retry, Unreachable, true, daily, now, "every 24h")
			if ended != 0 || next == nil || next.Attempt != i+1 || !next.At.Equal(now.Add(wait)) {
				t.Fatalf("failure %d: %+v, ended=%d; want rung %d at %v", i+1, next, ended, i+1, now.Add(wait))
			}
			time.Sleep(wait)
			if !time.Now().Equal(next.At) || !next.Fires(time.Now(), "every 24h") {
				t.Fatalf("rung %d failed to match at %v", i+1, next.At)
			}
			if next.Fires(time.Now(), "0 9 * * 1") {
				t.Fatal("retry rung matched after schedule expression changed")
			}
			retry = next
		}
		// Fourth failure exhausts the 3-rung retry ladder and defers to the next scheduled run.
		next, ended := Plan(retry, Unreachable, true, daily, time.Now(), "every 24h")
		if next != nil || ended != 3 {
			t.Fatalf("exhausted ladder returned next=%+v ended=%d, want nil and 3", next, ended)
		}
		if said := Spent(ended); !strings.Contains(said, "3 times (after 5, 15 and 30 minutes)") || !strings.HasSuffix(said, ".") {
			t.Fatalf("Spent returned %q", said)
		}
		if took := time.Since(start); took != 50*time.Minute {
			t.Fatalf("ladder duration = %v, want 50m", took)
		}
	})
}

func TestRetryNeverOverlapsTheNextRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		// Every 2 minutes: next run precedes the 5m rung, so no retry is scheduled.
		if next, ended := Plan(nil, Unreachable, true, now.Add(2*time.Minute), now, "every 2m"); next != nil || ended != 0 {
			t.Fatalf("every 2m: %+v, %d; want nil retry", next, ended)
		}
		// Every 10 minutes: 5m rung fits, while 15m rung would exceed next run.
		tenth := now.Add(10 * time.Minute)
		first, _ := Plan(nil, Unreachable, true, tenth, now, "every 10m")
		if first == nil || !first.At.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("every 10m: %+v; want 5m rung", first)
		}
		time.Sleep(5 * time.Minute)
		if next, ended := Plan(first, Unreachable, true, tenth, time.Now(), "every 10m"); next != nil || ended != 1 {
			t.Fatalf("every 10m second failure: %+v, %d; want exhausted after 1 rung", next, ended)
		}
		// Rung matching the exact next run timestamp is skipped.
		if _, ok := Rung(0, time.Now().Add(5*time.Minute), time.Now()); ok {
			t.Fatal("rung equal to next run should not be scheduled")
		}
		// Zero next run, exhausted rungs, disallowed retry, non-unreachable failures, and nil receiver produce no retry.
		if _, ok := Rung(0, time.Time{}, time.Now()); ok {
			t.Fatal("zero next run should not return a rung")
		}
		if _, ok := Rung(len(Rungs), time.Now().Add(time.Hour*24), time.Now()); ok {
			t.Fatal("out-of-range rung index should return false")
		}
		if next, ended := Plan(first, Unreachable, false, tenth, time.Now(), "every 10m"); next != nil || ended != 0 {
			t.Fatal("disallowed retry should return nil")
		}
		if next, ended := Plan(first, Other, true, tenth.Add(time.Hour), time.Now(), "every 10m"); next != nil || ended != 0 {
			t.Fatal("non-unreachable failure should reset retry")
		}
		if (*Retry)(nil).Taken() != 0 || (*Retry)(nil).Fires(time.Now(), "") {
			t.Fatal("nil Retry should report 0 taken and never fire")
		}
	})
}

func TestQuotaHoldUnderTheFakeClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		resets := now.Add(2 * time.Hour)
		until := Until(resets)
		if !until.Equal(resets.Add(time.Minute)) {
			t.Fatalf("hold ends %v, want 1m past reset", until)
		}
		book := Read(nil)
		hold, changed := book.Hold(Hold{Provider: "openai", Until: until, Job: "a1", Kind: "rate_limit", Main: true}, now)
		if !changed || !hold.Since.Equal(now) {
			t.Fatalf("initial hold %+v, changed=%v", hold, changed)
		}
		// Matching provider and main-model jobs are blocked, and unrelated providers are not.
		if book.Holding("openai", now) == nil || book.Holding("", now) == nil || book.Holding("anthropic", now) != nil {
			t.Fatal("Holding matched unexpected providers")
		}
		// Shorter delays do not shorten existing delays, and longer delays extend them.
		if _, changed := book.Hold(Hold{Provider: "openai", Until: now.Add(time.Hour), Job: "b2"}, now); changed || book.Of("openai").Job != "a1" {
			t.Fatal("shorter delay overwrote existing entry")
		}
		later := until.Add(time.Hour)
		if held, changed := book.Hold(Hold{Provider: "openai", Until: later, Job: "c3"}, now); !changed || !held.Until.Equal(later) || !held.Main {
			t.Fatalf("extended delay: %+v, changed=%v", held, changed)
		}
		// Non-main provider holds do not block main-model jobs, and Active returns holds soonest-first.
		book.Hold(Hold{Provider: "groq", Until: now.Add(30 * time.Minute)}, now)
		if book.Holding("groq", now) == nil || len(book.Active(now)) != 2 || book.Active(now)[0].Provider != "groq" {
			t.Fatal("Active holds not sorted soonest first")
		}
		// Holds survive JSON serialization round-trips.
		book = Read(book.Bytes())
		if book.Holding("openai", time.Now()) == nil || !book.Of("openai").Until.Equal(later) {
			t.Fatal("hold lost across Read/Bytes round-trip")
		}
		// Holds remain active until exact expiry time.
		time.Sleep(time.Until(later) - time.Second)
		if book.Holding("openai", time.Now()) == nil {
			t.Fatal("hold expired early")
		}
		if book.Holding("groq", time.Now()) != nil {
			t.Fatal("expired groq hold still active")
		}
		time.Sleep(time.Second)
		if book.Holding("openai", time.Now()) != nil || book.Holding("", time.Now()) != nil || len(book.Active(time.Now())) != 0 {
			t.Fatal("hold stayed active past expiry")
		}
		// New entries prune expired delays, and Lift removes matching delays.
		book.Hold(Hold{Provider: "provider-a", Until: time.Now().Add(time.Hour)}, time.Now())
		if len(book.Holds) != 1 || !book.Lift("provider-a") || book.Lift("provider-a") || len(book.Holds) != 0 {
			t.Fatalf("holds after prune and lift: %+v", book.Holds)
		}
		if len(Read([]byte("{")).Holds) != 0 || len(Read([]byte(`{"holds":[{"until":"2030-01-01T00:00:00Z"},null]}`)).Holds) != 0 {
			t.Fatal("invalid JSON or providerless hold should be discarded")
		}
	})
}

func TestWhatRunsWhenTheHoldEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		end := Until(now.Add(20 * time.Hour))
		week := 7 * 24 * time.Hour
		// Weekly job with catch-up enabled recovers once when its next run is far past the hold end.
		if !Recovery(now.Add(week), end, week, true, true, false) {
			t.Fatal("weekly job should trigger recovery fire")
		}
		for name, made := range map[string]bool{
			"catch-up off":                     Recovery(now.Add(week), end, week, false, true, false),
			"manual run":                       Recovery(now.Add(week), end, week, true, false, false),
			"already recovered":                Recovery(now.Add(week), end, week, true, true, true),
			"next run inside the delay window": Recovery(end.Add(-time.Minute), end, time.Hour, true, true, false),
			"next run soon after":              Recovery(end.Add(10*time.Minute), end, time.Hour, true, true, false),
			"no cadence":                       Recovery(now.Add(week), end, 0, true, true, false),
		} {
			if made {
				t.Fatalf("%s unexpectedly triggered recovery", name)
			}
		}
		// Alert notice formats hold window and affected sibling count.
		at := time.Date(2026, 9, 18, 12, 1, 0, 0, time.UTC)
		want := "The provider's usage window is closed for about 2.0h. This job is held through 2026-09-18 14:02 UTC and resumes at the first " +
			"safe opportunity afterwards. No further alerts are sent while the provider is unavailable. 2 other jobs on the same provider " +
			"are held through 2026-09-18 14:02 UTC too."
		if got := Notice(at.Add(2*time.Hour), Until(at.Add(2*time.Hour)), at, true, 2); got != want {
			t.Fatalf("Notice = %q, want %q", got, want)
		}
		if got := Notice(at.Add(time.Hour), Until(at.Add(time.Hour)), at, false, 1); got !=
			"1 other job on the same provider is held through 2026-09-18 13:02 UTC too." {
			t.Fatalf("one-time Notice = %q", got)
		}
		if got := Notice(at.Add(time.Hour), Until(at.Add(time.Hour)), at, false, 0); got != "" {
			t.Fatalf("Notice with 0 other jobs = %q", got)
		}
	})
}
