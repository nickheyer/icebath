package sessions

import (
	"testing"
	"time"
)

// A time in seconds that the store reads back and writes again stores the same number: seconds undoes fromSeconds exactly for every float
// from a few months after 1970 on, also with a fraction finer than the nanoseconds a time keeps, and a time with whole nanoseconds keeps
// them through the column wherever a float holds them (upstream test_compact_stores_the_exact_epoch_timestamp_a_replacement_row_carries)
func TestSecondsUndoFromSecondsExactly(t *testing.T) {
	t.Parallel()
	for _, base := range []float64{1 << 23, 1e9, 1791234649.8550882, 4.1e9} {
		for k := range 20000 {
			x := base + float64(k)*1.37e-7
			if got := seconds(fromSeconds(x)); got != x {
				t.Fatalf("the time %.10f reads back and is written again as %.10f", x, got)
			}
		}
	}
	at := time.Unix(1791234649, 855088000)
	if got := fromSeconds(seconds(at)); got.Sub(at).Abs() > 120*time.Nanosecond {
		t.Errorf("the time %v reads back as %v", at, got)
	}
	if got := fromSeconds(-1.5); !got.Equal(time.Unix(-2, 500000000)) {
		t.Errorf("a time before 1970 reads back as %v", got)
	}
}
