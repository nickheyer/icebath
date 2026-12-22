package pausing

import (
	"testing"
	"testing/synctest"
	"time"
)

// job models the minimal pause and pin fields used by pausing tests.
type job struct {
	on              bool
	reason          string
	next, until     time.Time
	provider, model string
	recurring       bool
}

// pause disables the job until the given resume timestamp while preserving next.
func (j *job) pause(until time.Time) {
	j.on, j.until = false, until
}

// look checks whether a timed pause is due at now and resumes the job, returning whether it resumed.
func (j *job) look(now time.Time, period time.Duration) bool {
	if j.on || !Due(j.until, now) {
		return false
	}
	if !Keeps(j.recurring, j.next, now) {
		j.next = now.Add(period)
	}
	j.on, j.until, j.reason = true, time.Time{}, ""
	return true
}

func TestTheStatesOfAJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		period := time.Hour
		start := time.Now()
		// Created paused uses CreatedReason when omitted, trims provided reasons, and rejects reason without paused.
		reason, err := Created(true, "")
		if err != nil || reason != CreatedReason {
			t.Fatalf("paused without reason: %q, %v", reason, err)
		}
		if reason, err := Created(true, " Check the prompt first "); err != nil || reason != "Check the prompt first" {
			t.Fatalf("paused with reason: %q, %v", reason, err)
		}
		if _, err := Created(false, "why"); err == nil {
			t.Fatal("reason without paused should fail")
		}
		if reason, err := Created(false, ""); err != nil || reason != "" {
			t.Fatalf("unpaused job: %q, %v", reason, err)
		}
		j := &job{reason: reason, next: start.Add(period), recurring: true}
		// Indefinitely paused jobs do not auto-resume.
		time.Sleep(48 * time.Hour)
		if j.look(time.Now(), period) || j.on {
			t.Fatal("indefinitely paused job auto-resumed")
		}
		// Manual resume preserves past-due NextRunAt for recurring jobs.
		if !Keeps(j.recurring, j.next, time.Now()) {
			t.Fatal("missed run during pause should be preserved")
		}
		j.on, j.reason = true, ""
		// Timed pause stays paused until due, then resumes with missed run preserved.
		j.next = time.Now().Add(time.Hour)
		j.pause(time.Now().Add(3 * time.Hour))
		time.Sleep(3*time.Hour - time.Second)
		if j.look(time.Now(), period) {
			t.Fatal("job resumed before resume timestamp")
		}
		time.Sleep(time.Second)
		missed := j.next
		if !j.look(time.Now(), period) || !j.on || !j.until.IsZero() || !j.next.Equal(missed) || !j.next.Before(time.Now()) {
			t.Fatalf("at resume time: on=%v until=%v next=%v; want active with %v preserved", j.on, j.until, j.next, missed)
		}
		// Future runs and one-time jobs are not marked overdue by Keeps.
		if Keeps(true, time.Now().Add(time.Minute), time.Now()) || Keeps(false, time.Now().Add(-time.Minute), time.Now()) {
			t.Fatal("future or one-time run should not be kept overdue")
		}
		if Due(time.Time{}, time.Now()) {
			t.Fatal("zero resume timestamp should not be due")
		}
	})
}

func TestAPinnedModelSurvivesAChangeOfTheMainOne(t *testing.T) {
	// Pinning without explicit overrides captures the main model and lowercases provider.
	provider, model, err := Pin(true, false, "", "", "OpenAI", "model-a")
	if err != nil || provider != "openai" || model != "model-a" || !Pinned(provider, model) {
		t.Fatalf("pinned: %q %q %v", provider, model, err)
	}
	// Changing the main model does not affect pinned jobs, while unpinned jobs follow it.
	if p, m := Effective(provider, model, "anthropic", "model-b"); p != "openai" || m != "model-a" {
		t.Fatalf("pinned job resolved to %q %q after main model change", p, m)
	}
	if p, m := Effective("", "", "anthropic", "model-b"); p != "anthropic" || m != "model-b" {
		t.Fatalf("unpinned job resolved to %q %q", p, m)
	}
	// Re-pinning keeps existing overrides, named overrides replace them, and unpinning clears both.
	if p, m, _ := Pin(true, false, provider, model, "anthropic", "model-b"); p != "openai" || m != "model-a" {
		t.Fatalf("re-pin resolved to %q %q", p, m)
	}
	if p, m, _ := Pin(true, true, "groq", "model-c", "anthropic", "model-b"); p != "groq" || m != "model-c" {
		t.Fatalf("explicit pin override resolved to %q %q", p, m)
	}
	if p, m, _ := Pin(false, false, provider, model, "anthropic", "model-b"); p != "" || m != "" || Pinned(p, m) {
		t.Fatalf("unpin resolved to %q %q", p, m)
	}
	if _, _, err := Pin(true, false, "", "", "", ""); err == nil {
		t.Fatal("pinning without a main model should fail")
	}
}
