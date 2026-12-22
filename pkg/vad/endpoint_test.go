package vad

import (
	"testing"
	"time"
)

// level returns one detector frame whose samples all have value v, so its RMS is v.
func level(v int16) []int16 {
	frame := make([]int16, Frame)
	for i := range frame {
		frame[i] = v
	}
	return frame
}

// at returns the time of frame k of a capture that starts at start.
func at(start time.Time, k int) time.Time {
	return start.Add(time.Duration(k) * FrameMS * time.Millisecond)
}

// feed feeds count frames of value v from frame k on and returns the verdict of each.
func feed(e *Endpointer, start time.Time, k, count int, v int16) []Verdict {
	out := make([]Verdict, count)
	for i := range count {
		out[i] = e.Feed(level(v), at(start, k+i))
	}
	return out
}

func TestEndpointerConfirmsSpeechAfterConfirmTime(t *testing.T) {
	start := time.Unix(1000, 0)
	e := NewEndpointer(DefaultLimits(), start)
	verdicts := feed(e, start, 0, 11, 1000)
	for k, v := range verdicts[:10] {
		if v != Pending {
			t.Fatalf("frame %d = %v, want Pending before 300 ms of speech", k, v)
		}
	}
	if verdicts[10] != Confirmed || !e.Spoken() {
		t.Fatalf("frame 10 = %v (spoken %t), want Confirmed after 300 ms of speech", verdicts[10], e.Spoken())
	}
	if v := e.Feed(level(1000), at(start, 11)); v != Pending {
		t.Fatalf("frame 11 = %v, want Pending: confirmation is reported once", v)
	}
}

func TestEndpointerDipResetsUnconfirmedAttempt(t *testing.T) {
	start := time.Unix(1000, 0)
	e := NewEndpointer(DefaultLimits(), start)
	feed(e, start, 0, 5, 1000)
	// Quiet from frame 5 (150 ms) to frame 15 (450 ms) is a dip of 300 ms, which resets the attempt.
	feed(e, start, 5, 11, 0)
	if v := e.Feed(level(1000), at(start, 16)); v != Pending {
		t.Fatalf("speech after a 300 ms dip = %v, want Pending: the attempt starts again", v)
	}
	verdicts := feed(e, start, 17, 10, 1000)
	for i, v := range verdicts[:9] {
		if v != Pending {
			t.Fatalf("frame %d = %v, want Pending", 17+i, v)
		}
	}
	if verdicts[9] != Confirmed {
		t.Fatalf("frame 26 = %v, want Confirmed 300 ms after the attempt restarted", verdicts[9])
	}
}

func TestEndpointerShortDipKeepsAttempt(t *testing.T) {
	start := time.Unix(1000, 0)
	e := NewEndpointer(DefaultLimits(), start)
	feed(e, start, 0, 5, 1000)
	// Quiet from frame 5 (150 ms) to frame 9 (270 ms) is shorter than 300 ms.
	feed(e, start, 5, 5, 0)
	if v := e.Feed(level(1000), at(start, 10)); v != Confirmed {
		t.Fatalf("speech after a short dip = %v, want Confirmed: the attempt from frame 0 goes on", v)
	}
}

func TestEndpointerEndsOnTrailingSilence(t *testing.T) {
	start := time.Unix(1000, 0)
	e := NewEndpointer(DefaultLimits(), start)
	feed(e, start, 0, 11, 1000)
	// Silence starts at frame 11 (330 ms) and lasts 3 s at frame 111.
	for k := 11; k < 111; k++ {
		if v := e.Feed(level(0), at(start, k)); v != Pending {
			t.Fatalf("frame %d = %v, want Pending before 3 s of silence", k, v)
		}
	}
	if v := e.Feed(level(0), at(start, 111)); v != Ended || e.Reason() != EndSilence {
		t.Fatalf("frame 111 = %v (%q), want Ended for silence", v, e.Reason())
	}
	if v := e.Feed(level(1000), at(start, 112)); v != Ended {
		t.Fatalf("a frame after the end = %v, want Ended", v)
	}
}

func TestEndpointerResumedSpeechResetsSilence(t *testing.T) {
	start := time.Unix(1000, 0)
	e := NewEndpointer(DefaultLimits(), start)
	feed(e, start, 0, 11, 1000)
	feed(e, start, 11, 30, 0)
	// Speech resumes at frame 41 (1230 ms) for 300 ms, which resets the silence clock at frame 51.
	feed(e, start, 41, 11, 1000)
	// Silence starts again at frame 52 (1560 ms), so it lasts 3 s at frame 152, not at frame 111.
	for k := 52; k < 152; k++ {
		if v := e.Feed(level(0), at(start, k)); v != Pending {
			t.Fatalf("frame %d = %v, want Pending: resumed speech restarted the silence clock", k, v)
		}
	}
	if v := e.Feed(level(0), at(start, 152)); v != Ended || e.Reason() != EndSilence {
		t.Fatalf("frame 152 = %v (%q), want Ended for silence", v, e.Reason())
	}
}

func TestEndpointerEndsWithoutSpeech(t *testing.T) {
	start := time.Unix(1000, 0)
	e := NewEndpointer(DefaultLimits(), start)
	for k := range 500 {
		if v := e.Feed(level(0), at(start, k)); v != Pending {
			t.Fatalf("frame %d = %v, want Pending before 15 s", k, v)
		}
	}
	if v := e.Feed(level(0), at(start, 500)); v != Ended || e.Reason() != EndNoSpeech {
		t.Fatalf("frame 500 = %v (%q), want Ended for no speech", v, e.Reason())
	}
}

func TestEndpointerEndsAtMax(t *testing.T) {
	start := time.Unix(1000, 0)
	limits := DefaultLimits()
	limits.Max = time.Second
	e := NewEndpointer(limits, start)
	verdicts := feed(e, start, 0, 34, 1000)
	for k, v := range verdicts {
		if v == Ended {
			t.Fatalf("frame %d ended the capture before 1 s", k)
		}
	}
	if v := e.Feed(level(1000), at(start, 34)); v != Ended || e.Reason() != EndMax {
		t.Fatalf("frame 34 = %v (%q), want Ended at the longest capture", v, e.Reason())
	}

	limits.Max = 0
	e = NewEndpointer(limits, start)
	for k, v := range feed(e, start, 0, 4000, 1000) {
		if v == Ended {
			t.Fatalf("frame %d ended a capture with no longest limit", k)
		}
	}
}

func TestEndpointerKeep(t *testing.T) {
	start := time.Unix(1000, 0)
	short := NewEndpointer(DefaultLimits(), start)
	feed(short, start, 0, 9, 1000)
	if short.Keep() {
		t.Fatal("Keep() = true for 270 ms of audio, want false below 300 ms")
	}
	quiet := NewEndpointer(DefaultLimits(), start)
	feed(quiet, start, 0, 20, 100)
	if quiet.Keep() || quiet.Peak() != 100 {
		t.Fatalf("Keep() = %t with peak %d, want false below the threshold", quiet.Keep(), quiet.Peak())
	}
	kept := NewEndpointer(DefaultLimits(), start)
	feed(kept, start, 0, 20, 1000)
	if !kept.Keep() || kept.Seconds() != 0.6 {
		t.Fatalf("Keep() = %t for %.2f s at peak %d, want true", kept.Keep(), kept.Seconds(), kept.Peak())
	}
}

func TestEndpointerZeroLimitsTakeDefaults(t *testing.T) {
	want := DefaultLimits()
	want.Max = 0
	if got := NewEndpointer(Limits{}, time.Unix(0, 0)).Limits(); got != want {
		t.Fatalf("Limits() = %+v, want %+v", got, want)
	}
}

func TestFrames(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want int
	}{{0, 0}, {-time.Second, 0}, {time.Millisecond, 1}, {30 * time.Millisecond, 1}, {450 * time.Millisecond, 15}, {time.Second, 33}} {
		if got := Frames(c.d); got != c.want {
			t.Errorf("Frames(%v) = %d, want %d", c.d, got, c.want)
		}
	}
}
