package strs

import (
	"testing"
	"time"
)

// Each code a time format takes writes the time as C's strftime does, a - leaves a number unpadded, %% is a percent sign, and a code
// nobody knows, or a % that ends the format, stays as it was typed
func TestStrftimeWritesEachCode(t *testing.T) {
	at := time.Date(2026, 12, 1, 14, 5, 9, 0, time.UTC)
	for format, want := range map[string]string{"%H:%M": "14:05", "%I:%M %p": "02:05 PM", "[%H:%M:%S]": "[14:05:09]",
		"%Y-%m-%d": "2026-12-01", "100%%": "100%", "%Q": "%Q", "%": "%", "%a %e %b": "Tue  1 Dec", "%l:%M": " 2:05", "%-l:%M": "2:05",
		"%-d/%-m/%y": "1/12/26", "%F %T": "2026-12-01 14:05:09", "%B %A %j %w": "December Tuesday 335 2", "%Z %z": "UTC +0000"} {
		if got := Strftime(at, format); got != want {
			t.Errorf("%q writes %q, want %q", format, got, want)
		}
	}
}
