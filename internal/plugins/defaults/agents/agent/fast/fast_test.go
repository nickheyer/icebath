package fast

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

func TestAutoOpensForEachReplyAndExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		start := time.Now()
		if !w.Begin(provider.SpeedAuto, false, true, time.Minute, start) || !w.Open(time.Now()) {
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
		if !w.Begin(provider.SpeedAuto, false, true, time.Minute, time.Now()) || !w.Open(time.Now()) {
			t.Fatal("auto did not open the window for the next reply")
		}
	})
}

func TestExtendRunsTheWholeLengthAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		w.Begin(provider.SpeedAuto, false, true, time.Minute, time.Now())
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
			{"auto on a reply a person waits on", provider.SpeedAuto, false, true, time.Minute, true},
			{"auto on a run nobody watches", provider.SpeedAuto, true, false, time.Minute, false},
			{"cold on the first reply", provider.SpeedCold, true, true, time.Minute, true},
			{"cold on a later reply", provider.SpeedCold, false, true, time.Minute, false},
			{"cold on the first reply of a run nobody watches", provider.SpeedCold, true, false, time.Minute, false},
			{"priority asks with every request and opens no window", "priority", true, true, time.Minute, false},
			{"the usual tier", "", true, true, time.Minute, false},
			{"a window of no length", provider.SpeedAuto, true, true, 0, false},
			{"a window of a length below zero", provider.SpeedAuto, true, true, -time.Second, false},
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
		if provider.BoundedTier("priority") || provider.BoundedTier("ultrafast") || provider.BoundedTier("") ||
			!provider.BoundedTier(provider.SpeedAuto) || !provider.BoundedTier(provider.SpeedCold) {
			t.Fatal("BoundedTier tells the tiers that open a window wrongly")
		}
	})
}

func TestBeginAndCloseShutAnOpenWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		w.Begin(provider.SpeedAuto, false, true, time.Minute, time.Now())
		// A reply nobody waits on, such as a scheduled job's in the same session, shuts what the person's reply opened
		if w.Begin(provider.SpeedAuto, false, false, time.Minute, time.Now()) || w.Open(time.Now()) || w.Extend(time.Now()) {
			t.Fatal("a reply nobody waits on kept the window of the reply before it")
		}
		w.Begin(provider.SpeedCold, true, true, time.Minute, time.Now())
		w.Close()
		if w.Open(time.Now()) || w.Extend(time.Now()) {
			t.Fatal("a closed window stayed open, or the person's word opened it again")
		}
	})
}
