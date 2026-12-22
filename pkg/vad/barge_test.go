package vad

import (
	"testing"
	"time"
)

// calibrated returns a detector whose floor locked on 15 frames of ambient level.
func calibrated(t *testing.T, l BargeLimits, ambient float64) *Barge {
	t.Helper()
	b := NewBarge(l)
	for range 15 {
		if phase := b.Feed(ambient, false); phase != NoPhase {
			t.Fatalf("calibration tripped with %q", phase)
		}
	}
	if !b.locked {
		t.Fatal("the floor did not lock after 450 ms of ambient audio")
	}
	return b
}

// trips feeds level count times and returns the 1-based frame that first tripped, or 0.
func trips(b *Barge, level float64, playing bool, count int) (int, Phase) {
	for i := 1; i <= count; i++ {
		if phase := b.Feed(level, playing); phase != NoPhase {
			return i, phase
		}
	}
	return 0, NoPhase
}

func TestBargeCalibrationLocks(t *testing.T) {
	b := NewBarge(DefaultBargeLimits())
	for range 14 {
		b.Feed(100, false)
	}
	if b.locked {
		t.Fatal("the floor locked before 450 ms of ambient audio")
	}
	b.Feed(100, false)
	if !b.locked || b.Floor() != 200 {
		t.Fatalf("locked %t with floor %.0f, want locked at the quiet floor of 200", b.locked, b.Floor())
	}

	early := NewBarge(DefaultBargeLimits())
	early.Feed(100, false)
	early.Feed(100, true)
	if !early.locked {
		t.Fatal("the floor did not lock when playback started")
	}
}

func TestBargeGraceAfterPlaybackStarts(t *testing.T) {
	limits := DefaultBargeLimits()
	limits.Grace = 300 * time.Millisecond
	b := calibrated(t, limits, 100)
	// Ten frames of grace, then eight of ten frames above the trigger.
	if at, phase := trips(b, 3000, true, 30); at != 18 || phase != Playback {
		t.Fatalf("tripped at frame %d (%q), want frame 18 during playback after the grace window", at, phase)
	}
}

func TestBargeGraceOnlyAfterALongBreak(t *testing.T) {
	limits := DefaultBargeLimits()
	limits.Grace = 300 * time.Millisecond
	soon := calibrated(t, limits, 100)
	trips(soon, 3000, true, 18)
	for range 10 {
		soon.Feed(100, false)
	}
	if at, _ := trips(soon, 3000, true, 30); at != 8 {
		t.Fatalf("playback that resumed after 10 frames tripped at frame %d, want 8 with no new grace", at)
	}

	late := calibrated(t, limits, 100)
	trips(late, 3000, true, 18)
	for range 40 {
		late.Feed(100, false)
	}
	if at, _ := trips(late, 3000, true, 30); at != 18 {
		t.Fatalf("playback that resumed after 40 frames tripped at frame %d, want 18 after a new grace", at)
	}
}

func TestBargeTripWindow(t *testing.T) {
	limits := DefaultBargeLimits()
	limits.Grace = 0
	b := calibrated(t, limits, 100)
	for i := 1; i <= 7; i++ {
		if phase := b.Feed(3000, true); phase != NoPhase {
			t.Fatalf("frame %d tripped, want 8 of 10 frames above the trigger first", i)
		}
	}
	if phase := b.Feed(3000, true); phase != Playback {
		t.Fatalf("the eighth loud frame gave %q, want playback", phase)
	}
}

func TestBargePlaybackFloor(t *testing.T) {
	limits := DefaultBargeLimits()
	limits.Grace = 0
	limits.Multiplier = 1
	idle := calibrated(t, limits, 50)
	if at, _ := trips(idle, 399, false, 30); at != 0 {
		t.Fatalf("level 399 tripped at frame %d while nothing played, want no trip below twice the quiet level", at)
	}
	idle = calibrated(t, limits, 50)
	if at, phase := trips(idle, 400, false, 30); at != 8 || phase != Generation {
		t.Fatalf("level 400 tripped at frame %d (%q), want frame 8 while the reply is written", at, phase)
	}
	playing := calibrated(t, limits, 50)
	if at, _ := trips(playing, 1499, true, 30); at != 0 {
		t.Fatalf("level 1499 tripped at frame %d during playback, want no trip below the playback floor", at)
	}
	playing = calibrated(t, limits, 50)
	if at, phase := trips(playing, 1500, true, 30); at != 8 || phase != Playback {
		t.Fatalf("level 1500 tripped at frame %d (%q), want frame 8 during playback", at, phase)
	}
}

func TestBargeCeiling(t *testing.T) {
	limits := DefaultBargeLimits()
	limits.Grace = 0
	b := calibrated(t, limits, 2000)
	if at, _ := trips(b, 3999, false, 30); at != 0 {
		t.Fatalf("level 3999 tripped at frame %d in a loud room, want the trigger capped at 4000", at)
	}
	if at, _ := trips(b, 4000, false, 30); at != 8 {
		t.Fatalf("level 4000 tripped at frame %d, want frame 8 at the ceiling", at)
	}
}

func TestClosing(t *testing.T) {
	c := NewClosing(0, 0, 0)
	for i := 1; i < 41; i++ {
		if c.Feed(level(100)) {
			t.Fatalf("frame %d of quiet ended the capture before 1250 ms", i)
		}
	}
	if !c.Feed(level(100)) {
		t.Fatal("41 quiet frames did not end the capture")
	}
	loud := NewClosing(0, 0, time.Second)
	for i := 1; i < 33; i++ {
		if loud.Feed(level(1000)) {
			t.Fatalf("frame %d of speech ended the capture before the limit", i)
		}
	}
	if !loud.Feed(level(1000)) {
		t.Fatal("33 frames did not end a capture limited to 1 s")
	}
}
