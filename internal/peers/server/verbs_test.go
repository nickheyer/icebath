package server

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/peers"
)

// TestStandingShowsPeerTextSafely verifies standingSaid sanitizes run IDs, statuses, outputs, and errors while preserving newlines in output.
func TestStandingShowsPeerTextSafely(t *testing.T) {
	for _, c := range []struct {
		standing peers.Standing
		want     string
	}{
		{peers.Standing{Target: "spark", Run: "run_1\x1b[2J", Status: "in_progress\x1b[31m\n", Output: "partial out\x1b[2J\x1b[H\r\nnext",
			Waiting: 1}, "run_1 on spark: in progress\nWaiting on 1 approval.\npartial out\nnext"},
		{peers.Standing{Target: "spark/work", Run: "run_2", Status: "failed\x1b[31m", Error: "boom\x1b[2J\x07"},
			"run_2 on spark/work: failed\nBoom."},
		{peers.Standing{Target: "spark", Run: "run_3", Status: "completed", Output: "\x1b[2J\x07", Error: "\x1b]0;x\x07"},
			"run_3 on spark: completed"},
	} {
		if got := standingSaid(c.standing); got != c.want {
			t.Errorf("standingSaid() = %q, want %q", got, c.want)
		}
	}
}

// TestShownLineKeepsPeerTextOnOneLine verifies shownLine flattens and sanitizes peer text to a single line.
func TestShownLineKeepsPeerTextOnOneLine(t *testing.T) {
	for in, want := range map[string]string{
		"":                                  "",
		"1.4.2":                             "1.4.2",
		"1.4\x1b]0;pwned\x07.2\r\nwork\x08": "1.4.2 work",
		"\x1b[2J\u009b31m":                  "",
	} {
		if got := shownLine(in); got != want {
			t.Errorf("shownLine(%q) = %q, want %q", in, got, want)
		}
	}
}
