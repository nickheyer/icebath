package fast

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func TestAutoOpensForEachReplyAndExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		start := time.Now()
		if !w.Begin(provider.SpeedAuto, false, true, time.Minute, start) || !w.Open(time.Now()) {
			t.Fatal("Begin() did not open window for watched auto reply")
		}
		if got := w.Until(time.Now()); !got.Equal(start.Add(time.Minute)) {
			t.Fatalf("Until() = %v, want %v", got, start.Add(time.Minute))
		}
		time.Sleep(59 * time.Second)
		if !w.Open(time.Now()) {
			t.Fatal("window closed before 1m elapsed")
		}
		time.Sleep(time.Second)
		if w.Open(time.Now()) || !w.Until(time.Now()).IsZero() {
			t.Fatal("window stayed open past 1m")
		}
		// Next reply opens a new window regardless of prior expiration.
		if !w.Begin(provider.SpeedAuto, false, true, time.Minute, time.Now()) || !w.Open(time.Now()) {
			t.Fatal("Begin() did not open window for subsequent reply")
		}
	})
}

func TestExtendRunsTheWholeLengthAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		w.Begin(provider.SpeedAuto, false, true, time.Minute, time.Now())
		time.Sleep(40 * time.Second)
		if !w.Extend(time.Now()) {
			t.Fatal("Extend() returned false for active window")
		}
		time.Sleep(50 * time.Second)
		if !w.Open(time.Now()) {
			t.Fatal("window closed 50s after Extend() at 40s")
		}
		time.Sleep(10 * time.Second)
		if w.Open(time.Now()) {
			t.Fatal("window stayed open 1m after last Extend()")
		}
		// User interaction reopens an expired window while the same reply is active.
		if !w.Extend(time.Now()) || !w.Open(time.Now()) {
			t.Fatal("Extend() did not reopen expired window during active reply")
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
			{"auto on watched reply", provider.SpeedAuto, false, true, time.Minute, true},
			{"auto on unwatched run", provider.SpeedAuto, true, false, time.Minute, false},
			{"cold on first reply", provider.SpeedCold, true, true, time.Minute, true},
			{"cold on later reply", provider.SpeedCold, false, true, time.Minute, false},
			{"cold on unwatched first reply", provider.SpeedCold, true, false, time.Minute, false},
			{"priority always per-request without window", "priority", true, true, time.Minute, false},
			{"default tier", "", true, true, time.Minute, false},
			{"zero duration window", provider.SpeedAuto, true, true, 0, false},
			{"negative duration window", provider.SpeedAuto, true, true, -time.Second, false},
		}
		for _, c := range cases {
			var w Window
			if opened := w.Begin(c.tier, c.first, c.watched, c.length, now); opened != c.wantOpen || w.Open(now) != c.wantOpen {
				t.Errorf("%s: opened=%v open=%v, want %v", c.name, opened, w.Open(now), c.wantOpen)
			}
			// Extend must not open a window that Begin never opened.
			if !c.wantOpen && (w.Extend(now) || w.Open(now)) {
				t.Errorf("%s: Extend() opened a window when Begin() did not", c.name)
			}
		}
		if provider.BoundedTier("priority") || provider.BoundedTier("ultrafast") || provider.BoundedTier("") ||
			!provider.BoundedTier(provider.SpeedAuto) || !provider.BoundedTier(provider.SpeedCold) {
			t.Fatal("BoundedTier returned unexpected result")
		}
	})
}

func TestBeginAndCloseShutAnOpenWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Window
		w.Begin(provider.SpeedAuto, false, true, time.Minute, time.Now())
		// An unwatched reply (e.g., scheduled job) in the same session closes any prior window.
		if w.Begin(provider.SpeedAuto, false, false, time.Minute, time.Now()) || w.Open(time.Now()) || w.Extend(time.Now()) {
			t.Fatal("unwatched Begin() failed to close previous window")
		}
		w.Begin(provider.SpeedCold, true, true, time.Minute, time.Now())
		w.Close()
		if w.Open(time.Now()) || w.Extend(time.Now()) {
			t.Fatal("Close() failed to shut window")
		}
	})
}
