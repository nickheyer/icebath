package audio

import (
	"testing"
	"time"
)

// largest returns the largest absolute value among samples.
func largest(samples []int16) int {
	peak := 0
	for _, v := range samples {
		peak = max(peak, abs(int(v)))
	}
	return peak
}

// abs returns the absolute value of v.
func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func TestCueLengths(t *testing.T) {
	for _, rate := range []int{16000, 48000} {
		if got, want := len(StartCue(0.3, rate)), int(float64(rate)*0.12); got != want {
			t.Errorf("StartCue at %d Hz has %d samples, want %d", rate, got, want)
		}
		tone, gap := int(float64(rate)*0.12), int(float64(rate)*0.06)
		if got := len(StopCue(0.3, rate)); got != 2*tone+gap {
			t.Errorf("StopCue at %d Hz has %d samples, want two tones and a gap of %d", rate, got, 2*tone+gap)
		}
		cues := ThinkingCues(0.3, rate)
		if len(cues) != 2 || len(cues[0]) != int(float64(rate)*0.16) || len(cues[1]) != len(cues[0]) {
			t.Errorf("ThinkingCues at %d Hz = %d glides, want two of 0.16 s", rate, len(cues))
		}
	}
	if len(StartCue(0.3, 0)) != len(StartCue(0.3, 16000)) {
		t.Error("a rate of 0 is not 16 kHz")
	}
}

func TestBeepFadesAndGap(t *testing.T) {
	tone := Beep(660, 0.12, 2, 1, 16000)
	if abs(int(tone[0])) > 1 || abs(int(tone[1919])) > 1000 {
		t.Fatalf("the first tone starts at %d and ends at %d, want fades near zero", tone[0], tone[1919])
	}
	for i, v := range tone[1920 : 1920+960] {
		if v != 0 {
			t.Fatalf("sample %d of the 60 ms gap is %d, want silence", i, v)
		}
	}
	if peak := largest(tone); peak < 30000 {
		t.Fatalf("full volume peaks at %d, want near 32767", peak)
	}
}

func TestToneVolumeIsClamped(t *testing.T) {
	if peak := largest(StartCue(5, 16000)); peak > 32767 || peak < 30000 {
		t.Fatalf("volume 5 peaks at %d, want the full-volume peak", peak)
	}
	if peak := largest(StartCue(-1, 16000)); peak != 0 {
		t.Fatalf("volume -1 peaks at %d, want silence", peak)
	}
	if peak := largest(Blip(392, 1, 16000)); peak > 32767/2+1 {
		t.Fatalf("a thinking glide peaks at %d, want at most half volume", peak)
	}
}

func TestThinkingPause(t *testing.T) {
	for range 200 {
		if pause := ThinkingPause(); pause < 800*time.Millisecond || pause >= 1200*time.Millisecond {
			t.Fatalf("ThinkingPause() = %v, want 800 ms to 1200 ms", pause)
		}
	}
}

func TestLinspace(t *testing.T) {
	got := Linspace(0, 1, 5, true)
	want := []float64{0, 0.25, 0.5, 0.75, 1}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Linspace(0, 1, 5, true) = %v, want %v", got, want)
		}
	}
	if open := Linspace(0, 1, 4, false); open[3] != 0.75 {
		t.Fatalf("Linspace(0, 1, 4, false) = %v, want it to stop before 1", open)
	}
	if one := Linspace(3, 9, 1, true); len(one) != 1 || one[0] != 3 {
		t.Fatalf("Linspace(3, 9, 1, true) = %v, want [3]", one)
	}
	if len(Linspace(0, 1, -2, true)) != 0 {
		t.Fatal("a negative count gave values")
	}
}
