package vad

import (
	"slices"
	"testing"
)

func TestLevels(t *testing.T) {
	if RMS(nil) != 0 {
		t.Fatal("RMS of an empty block is not 0")
	}
	if got := RMS([]int16{3, -4, 3, -4}); got < 3.535 || got > 3.536 {
		t.Fatalf("RMS = %f, want the root mean square 3.5355", got)
	}
	if got := Peak([]int16{-32768, 100, 32767}); got != 32768 {
		t.Fatalf("Peak = %d, want 32768 for the lowest sample", got)
	}
	if Peak(nil) != 0 {
		t.Fatal("Peak of an empty block is not 0")
	}
}

func TestSamplesRoundTrip(t *testing.T) {
	samples := []int16{0, 1, -1, 32767, -32768, 1234}
	if got := Samples(Bytes(samples)); !slices.Equal(got, samples) {
		t.Fatalf("Samples(Bytes(x)) = %v, want %v", got, samples)
	}
	if got := Samples([]byte{1, 0, 9}); !slices.Equal(got, []int16{1}) {
		t.Fatalf("Samples kept a trailing odd byte: %v", got)
	}
}
