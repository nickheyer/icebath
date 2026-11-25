package fast

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestAutoOpensForEachReplyAndExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		start := time.Now()
		if !w.Begin(Auto, false, true, time.Minute, start) || !w.Open(time.Now()) {
			t.Fatal("auto did not open the window for a reply a person waits on")
		}
		if got := w.Until(time.Now()); !got.Equal(start.Add(time.Minute)) {
			t.Fatalf("the window closes at %v, want a minute from the start, %v", got, start.Add(time.Minute))
		}
		time.Sleep(59 * time.Second)
		if !w.Open(time.Now()) {
			t.Fatal("the window closed before its minute was over")
		}
		time.Sleep(time.Second)
		if w.Open(time.Now()) || !w.Until(time.Now()).IsZero() {
			t.Fatal("the window stayed open past its minute")
		}
		// The next reply opens it again, whatever the session's history
		if !w.Begin(Auto, false, true, time.Minute, time.Now()) || !w.Open(time.Now()) {
			t.Fatal("auto did not open the window for the next reply")
		}
	})
}

func TestExtendRunsTheWholeLengthAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		w.Begin(Auto, false, true, time.Minute, time.Now())
		time.Sleep(40 * time.Second)
		if !w.Extend(time.Now()) {
			t.Fatal("a window the reply opened was not extended")
		}
		time.Sleep(50 * time.Second)
		if !w.Open(time.Now()) {
			t.Fatal("the window closed 90 s after it opened though the person steered the reply at 40 s")
		}
		time.Sleep(10 * time.Second)
		if w.Open(time.Now()) {
			t.Fatal("the window stayed open a minute past the person's last word")
		}
		// A window that closed is opened again by the person's word while the reply that opened it runs
		if !w.Extend(time.Now()) || !w.Open(time.Now()) {
			t.Fatal("the person's word did not open the closed window of the reply again")
		}
	})
}

func TestWhatOpensNoWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		cases := []struct {
			name     string
			tier     string
			first    bool
			watched  bool
			length   time.Duration
			wantOpen bool
		}{
			{"auto on a reply a person waits on", Auto, false, true, time.Minute, true},
			{"auto on a run nobody watches", Auto, true, false, time.Minute, false},
			{"cold on the first reply", Cold, true, true, time.Minute, true},
			{"cold on a later reply", Cold, false, true, time.Minute, false},
			{"cold on the first reply of a run nobody watches", Cold, true, false, time.Minute, false},
			{"priority asks with every request and opens no window", "priority", true, true, time.Minute, false},
			{"the usual tier", "", true, true, time.Minute, false},
			{"a window of no length", Auto, true, true, 0, false},
			{"a window of a length below zero", Auto, true, true, -time.Second, false},
		}
		for _, c := range cases {
			var w Window
			if opened := w.Begin(c.tier, c.first, c.watched, c.length, now); opened != c.wantOpen || w.Open(now) != c.wantOpen {
				t.Errorf("%s: opened %v, open %v; want %v", c.name, opened, w.Open(now), c.wantOpen)
			}
			// What a reply did not open, the person's word does not open either
			if !c.wantOpen && (w.Extend(now) || w.Open(now)) {
				t.Errorf("%s: the person's word opened a window the reply never opened", c.name)
			}
		}
		if Bounded("priority") || Bounded("ultrafast") || Bounded("") || !Bounded(Auto) || !Bounded(Cold) {
			t.Fatal("Bounded tells the tiers that open a window wrongly")
		}
	})
}

func TestBeginAndCloseShutAnOpenWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		w.Begin(Auto, false, true, time.Minute, time.Now())
		// A reply nobody waits on, such as a scheduled job's in the same session, shuts what the person's reply opened
		if w.Begin(Auto, false, false, time.Minute, time.Now()) || w.Open(time.Now()) || w.Extend(time.Now()) {
			t.Fatal("a reply nobody waits on kept the window of the reply before it")
		}
		w.Begin(Cold, true, true, time.Minute, time.Now())
		w.Close()
		if w.Open(time.Now()) || w.Extend(time.Now()) {
			t.Fatal("a closed window stayed open, or the person's word opened it again")
		}
	})
}

func TestLatchLeavesTheModelOutForAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Latch
		start := time.Now()
		if l.Latched("claude-opus-5", start) || !l.Until("claude-opus-5", start).IsZero() {
			t.Fatal("a model nobody refused is left out")
		}
		if !l.Mark("claude-opus-5", start) {
			t.Fatal("the first refusal did not mark the model")
		}
		if l.Mark("claude-opus-5", time.Now()) {
			t.Fatal("a second refusal of a model left out already marked it anew")
		}
		if l.Mark("", start) || l.Latched("", start) {
			t.Fatal("a request with no model was marked")
		}
		if !l.Latched("claude-opus-5", time.Now()) || l.Latched("claude-opus-5-5", time.Now()) {
			t.Fatal("the latch does not hold the refused model alone")
		}
		if got := l.Until("claude-opus-5", time.Now()); !got.Equal(start.Add(Again)) {
			t.Fatalf("the model is asked again at %v, want an hour after the refusal, %v", got, start.Add(Again))
		}
		if held := l.Held(time.Now()); len(held) != 1 || !held["claude-opus-5"].Equal(start.Add(Again)) {
			t.Fatalf("the latch lists %v, want the one refused model until an hour after its refusal", held)
		}
		time.Sleep(Again - time.Second)
		if !l.Latched("claude-opus-5", time.Now()) {
			t.Fatal("the model was asked again before the hour was over")
		}
		time.Sleep(time.Second)
		if l.Latched("claude-opus-5", time.Now()) || !l.Until("claude-opus-5", time.Now()).IsZero() || len(l.Held(time.Now())) != 0 {
			t.Fatal("the model is still left out an hour after its refusal")
		}
		if !l.Mark("claude-opus-5", time.Now()) {
			t.Fatal("a refusal after the hour did not mark the model again")
		}
	})
}
