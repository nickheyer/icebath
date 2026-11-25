package pausing

import (
	"testing"
	"testing/synctest"
	"time"
)

// A job as these rules see it: whether it runs, its next run, until when it is paused, and the model it names
type job struct {
	on              bool
	reason          string
	next, until     time.Time
	provider, model string
	recurring       bool
}

// Pauses the job until the moment, its next run kept, as alpha's pause keeps it
func (j *job) pause(until time.Time) {
	j.on, j.until = false, until
}

// The look of the scheduler at now: a paused job whose time came resumes by alpha's rule, its schedule's next run from now taken where
// it keeps none; whether it resumed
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
		// Made paused: alpha's reason when none is given, the given one else, refused without paused
		reason, err := Created(true, "")
		if err != nil || reason != CreatedReason {
			t.Fatalf("made paused with no reason: %q, %v", reason, err)
		}
		if reason, err := Created(true, " Check the prompt first "); err != nil || reason != "Check the prompt first" {
			t.Fatalf("made paused with a reason: %q, %v", reason, err)
		}
		if _, err := Created(false, "why"); err == nil {
			t.Fatal("a reason without paused was taken")
		}
		if reason, err := Created(false, ""); err != nil || reason != "" {
			t.Fatalf("made running: %q, %v", reason, err)
		}
		j := &job{reason: reason, next: start.Add(period), recurring: true}
		// Paused with no end, it never resumes by itself
		time.Sleep(48 * time.Hour)
		if j.look(time.Now(), period) || j.on {
			t.Fatal("a job paused with no end resumed by itself")
		}
		// A person resumes it: the run that came while it was paused stays due, for the misfire rule to fire or skip
		if !Keeps(j.recurring, j.next, time.Now()) {
			t.Fatal("the run missed while paused was not kept due")
		}
		j.on, j.reason = true, ""
		// Paused until three hours from now: it waits, then resumes once its time came, the run missed meanwhile kept due
		j.next = time.Now().Add(time.Hour)
		j.pause(time.Now().Add(3 * time.Hour))
		time.Sleep(3*time.Hour - time.Second)
		if j.look(time.Now(), period) {
			t.Fatal("a job resumed before its time")
		}
		time.Sleep(time.Second)
		missed := j.next
		if !j.look(time.Now(), period) || !j.on || !j.until.IsZero() || !j.next.Equal(missed) || !j.next.Before(time.Now()) {
			t.Fatalf("at its time: on %v, until %v, next %v; want it on with the missed run %v kept due", j.on, j.until, j.next, missed)
		}
		// A run still to come while paused is left to come; a one-time job takes its schedule's run
		if Keeps(true, time.Now().Add(time.Minute), time.Now()) || Keeps(false, time.Now().Add(-time.Minute), time.Now()) {
			t.Fatal("a run to come, or a one-time job's, was kept as due")
		}
		if Due(time.Time{}, time.Now()) {
			t.Fatal("a pause with no end was due")
		}
	})
}

func TestAPinnedModelSurvivesAChangeOfTheMainOne(t *testing.T) {
	// Pinned with no model of its own: the main model and its provider, the provider as the settings name it in lower case
	provider, model, err := Pin(true, false, "", "", "OpenAI", "gpt-5")
	if err != nil || provider != "openai" || model != "gpt-5" || !Pinned(provider, model) {
		t.Fatalf("pinned: %q %q %v", provider, model, err)
	}
	// The main model changes: the pinned job keeps its own, one that follows the main model takes the new one
	if p, m := Effective(provider, model, "anthropic", "claude-opus"); p != "openai" || m != "gpt-5" {
		t.Fatalf("the pinned job runs on %q %q after the main model changed", p, m)
	}
	if p, m := Effective("", "", "anthropic", "claude-opus"); p != "anthropic" || m != "claude-opus" {
		t.Fatalf("a job following the main model runs on %q %q", p, m)
	}
	// Pinned again keeps its own; a model named with the pin wins; unpinned follows the main model
	if p, m, _ := Pin(true, false, provider, model, "anthropic", "claude-opus"); p != "openai" || m != "gpt-5" {
		t.Fatalf("pinned again: %q %q", p, m)
	}
	if p, m, _ := Pin(true, true, "groq", "llama", "anthropic", "claude-opus"); p != "groq" || m != "llama" {
		t.Fatalf("a model named with the pin: %q %q", p, m)
	}
	if p, m, _ := Pin(false, false, provider, model, "anthropic", "claude-opus"); p != "" || m != "" || Pinned(p, m) {
		t.Fatalf("unpinned: %q %q", p, m)
	}
	if _, _, err := Pin(true, false, "", "", "", ""); err == nil {
		t.Fatal("a pin with no main model was taken")
	}
}
