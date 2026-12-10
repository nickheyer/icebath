package sessions

import (
	"testing"
	"time"
)

// Verify seconds(fromSeconds(x)) round-trips float64 epoch timestamps exactly.
func TestSecondsUndoFromSecondsExactly(t *testing.T) {
	t.Parallel()
	for _, base := range []float64{1 << 23, 1e9, 1791234649.8550882, 4.1e9} {
		for k := range 20000 {
			x := base + float64(k)*1.37e-7
			if got := seconds(fromSeconds(x)); got != x {
				t.Fatalf("timestamp %.10f round-tripped as %.10f", x, got)
			}
		}
	}
	at := time.Unix(1791234649, 855088000)
	if got := fromSeconds(seconds(at)); got.Sub(at).Abs() > 120*time.Nanosecond {
		t.Errorf("round-tripped %v as %v", at, got)
	}
	if got := fromSeconds(-1.5); !got.Equal(time.Unix(-2, 500000000)) {
		t.Errorf("pre-1970 timestamp = %v", got)
	}
}
