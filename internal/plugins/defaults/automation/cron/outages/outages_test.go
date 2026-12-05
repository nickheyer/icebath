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
		// Each failure to reach the model takes the next rung, 5, 15 then 30 minutes after it, as the fake clock reaches each
		var retry *Retry
		for i, wait := range Rungs {
			now := time.Now()
			next, ended := Plan(retry, Unreachable, true, daily, now, "every 24h")
			if ended != 0 || next == nil || next.Attempt != i+1 || !next.At.Equal(now.Add(wait)) {
				t.Fatalf("failure %d: %+v, ended after %d; want rung %d at %v", i+1, next, ended, i+1, now.Add(wait))
			}
			time.Sleep(wait)
			if !time.Now().Equal(next.At) || !next.Fires(time.Now(), "every 24h") {
				t.Fatalf("rung %d does not fire at %v", i+1, next.At)
			}
			if next.Fires(time.Now(), "0 9 * * 1") {
				t.Fatal("a rung set for another schedule fires after the schedule changed")
			}
			retry = next
		}
		// A fourth failure ends the ladder after its three rungs, the job left to its next run
		next, ended := Plan(retry, Unreachable, true, daily, time.Now(), "every 24h")
		if next != nil || ended != 3 {
			t.Fatalf("after the last rung, the next retry is %+v and the ladder ended after %d, want nil and 3", next, ended)
		}
		if said := Spent(ended); !strings.Contains(said, "3 times, after 5, 15 and 30 minutes") || !strings.HasSuffix(said, ".") {
			t.Fatalf("spent words %q", said)
		}
		if took := time.Since(start); took != 50*time.Minute {
			t.Fatalf("the ladder took %v of the fake clock, want 50 min", took)
		}
	})
}

func TestRetryNeverOverlapsTheNextRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		// Every 2 minutes: the next run comes before the first rung, so it is the run again and no rung is taken
		if next, ended := Plan(nil, Unreachable, true, now.Add(2*time.Minute), now, "every 2m"); next != nil || ended != 0 {
			t.Fatalf("every 2 min: %+v, %d; want the next run to be the retry", next, ended)
		}
		// Every 10 minutes: the 5 minute rung comes first, the 15 minute one would pass the next run, so the ladder ends after one rung
		tenth := now.Add(10 * time.Minute)
		first, _ := Plan(nil, Unreachable, true, tenth, now, "every 10m")
		if first == nil || !first.At.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("every 10 min: %+v; want the 5 min rung", first)
		}
		time.Sleep(5 * time.Minute)
		if next, ended := Plan(first, Unreachable, true, tenth, time.Now(), "every 10m"); next != nil || ended != 1 {
			t.Fatalf("every 10 min, second failure: %+v, %d; want the ladder ended after 1 rung", next, ended)
		}
		// A rung landing on the next run exactly is that run
		if _, ok := Rung(0, time.Now().Add(5*time.Minute), time.Now()); ok {
			t.Fatal("a rung at the moment of the next run was taken, so two runs of the job would meet")
		}
		// No next run, every rung taken, the ladder off, a one-time job, a run that reached the model: no retry
		if _, ok := Rung(0, time.Time{}, time.Now()); ok {
			t.Fatal("a job with no next run took a rung")
		}
		if _, ok := Rung(len(Rungs), time.Now().Add(time.Hour*24), time.Now()); ok {
			t.Fatal("a rung past the last was taken")
		}
		if next, ended := Plan(first, Unreachable, false, tenth, time.Now(), "every 10m"); next != nil || ended != 0 {
			t.Fatal("the ladder went on while it may not")
		}
		if next, ended := Plan(first, Other, true, tenth.Add(time.Hour), time.Now(), "every 10m"); next != nil || ended != 0 {
			t.Fatal("a run that reached the model kept the ladder")
		}
		if (*Retry)(nil).Taken() != 0 || (*Retry)(nil).Fires(time.Now(), "") {
			t.Fatal("no retry took rungs or fires")
		}
	})
}

func TestQuotaHoldUnderTheFakeClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		resets := now.Add(2 * time.Hour)
		until := Until(resets)
		if !until.Equal(resets.Add(time.Minute)) {
			t.Fatalf("hold ends %v, want a minute past the reset", until)
		}
		book := Read(nil)
		hold, changed := book.Hold(Hold{Provider: "openai", Until: until, Job: "a1", Kind: "rate_limit", Main: true}, now)
		if !changed || !hold.Since.Equal(now) {
			t.Fatalf("first hold %+v, changed %v", hold, changed)
		}
		// The provider's jobs and the jobs that follow the main model are held. Another provider's are not
		if book.Holding("openai", now) == nil || book.Holding("", now) == nil || book.Holding("anthropic", now) != nil {
			t.Fatal("the hold holds the wrong jobs")
		}
		// A hold ending sooner leaves the longer one. One ending later lengthens it
		if _, changed := book.Hold(Hold{Provider: "openai", Until: now.Add(time.Hour), Job: "b2"}, now); changed || book.Of("openai").Job != "a1" {
			t.Fatal("a shorter hold shortened the hold")
		}
		later := until.Add(time.Hour)
		if held, changed := book.Hold(Hold{Provider: "openai", Until: later, Job: "c3"}, now); !changed || !held.Until.Equal(later) || !held.Main {
			t.Fatalf("a longer hold: %+v, changed %v", held, changed)
		}
		// Another provider's hold does not hold the main model's jobs unless its job ran on it
		book.Hold(Hold{Provider: "groq", Until: now.Add(30 * time.Minute)}, now)
		if book.Holding("groq", now) == nil || len(book.Active(now)) != 2 || book.Active(now)[0].Provider != "groq" {
			t.Fatal("holds are not listed soonest end first")
		}
		// Kept across a restart
		book = Read(book.Bytes())
		if book.Holding("openai", time.Now()) == nil || !book.Of("openai").Until.Equal(later) {
			t.Fatal("the hold did not survive its file")
		}
		// Held through the reset and the slack, free at the end exactly
		time.Sleep(later.Sub(time.Now()) - time.Second)
		if book.Holding("openai", time.Now()) == nil {
			t.Fatal("the hold ended before its end")
		}
		if book.Holding("groq", time.Now()) != nil {
			t.Fatal("an ended hold still holds")
		}
		time.Sleep(time.Second)
		if book.Holding("openai", time.Now()) != nil || book.Holding("", time.Now()) != nil || len(book.Active(time.Now())) != 0 {
			t.Fatal("the hold lasted past its end")
		}
		// A new hold drops those that ended. A user lifts one
		book.Hold(Hold{Provider: "provider-a", Until: time.Now().Add(time.Hour)}, time.Now())
		if len(book.Holds) != 1 || !book.Lift("provider-a") || book.Lift("provider-a") || len(book.Holds) != 0 {
			t.Fatalf("holds after the ended ones were dropped and one lifted: %+v", book.Holds)
		}
		if len(Read([]byte("{")).Holds) != 0 || len(Read([]byte(`{"holds":[{"until":"2030-01-01T00:00:00Z"},null]}`)).Holds) != 0 {
			t.Fatal("a broken file or a hold with no provider was read as holds")
		}
	})
}

func TestWhatRunsWhenTheHoldEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		end := Until(now.Add(20 * time.Hour))
		week := 7 * 24 * time.Hour
		// A weekly job whose fire met the limit gets its run made up once, at the end, when its misfire rule makes runs up
		if !Recovery(now.Add(week), end, week, true, true, false) {
			t.Fatal("the weekly job's missed run was not made up")
		}
		for name, made := range map[string]bool{
			"catch-up off":             Recovery(now.Add(week), end, week, false, true, false),
			"run by hand":              Recovery(now.Add(week), end, week, true, false, false),
			"made up once already":     Recovery(now.Add(week), end, week, true, true, true),
			"next run inside the hold": Recovery(end.Add(-time.Minute), end, time.Hour, true, true, false),
			"next run soon after":      Recovery(end.Add(10*time.Minute), end, time.Hour, true, true, false),
			"no cadence":               Recovery(now.Add(week), end, 0, true, true, false),
		} {
			if made {
				t.Fatalf("%s: a run was made up", name)
			}
		}
		// What the user is told, as alpha words it, with the other jobs held beside it
		at := time.Date(2026, 9, 18, 12, 1, 0, 0, time.UTC)
		want := "The provider's usage window is closed for about 2.0h. This job is held through 2026-09-18 14:02 UTC and resumes at the first " +
			"safe opportunity afterwards. No further alerts are sent while the provider is unavailable. 2 other jobs on the same provider " +
			"are held through 2026-09-18 14:02 UTC too."
		if got := Notice(at.Add(2*time.Hour), Until(at.Add(2*time.Hour)), at, true, 2); got != want {
			t.Fatalf("notice %q, want %q", got, want)
		}
		if got := Notice(at.Add(time.Hour), Until(at.Add(time.Hour)), at, false, 1); got !=
			"1 other job on the same provider is held through 2026-09-18 13:02 UTC too." {
			t.Fatalf("notice of a one-time job %q", got)
		}
		if got := Notice(at.Add(time.Hour), Until(at.Add(time.Hour)), at, false, 0); got != "" {
			t.Fatalf("notice of a one-time job holding nothing else %q", got)
		}
	})
}
