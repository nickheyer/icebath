package dispatch

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verify memory-pressure warnings log only on state transitions per board, and the derived task cap logs only when resized.
func TestLowMemoryIsLoggedAsItChangesNotAtEveryPass(t *testing.T) {
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out).Level(zerolog.InfoLevel)
	t.Cleanup(func() { log.Logger = was })
	// Count buffered log lines containing text and reset the buffer.
	logged := func(text string) int {
		n := 0
		for line := range strings.Lines(out.String()) {
			if strings.Contains(line, text) {
				n++
			}
		}
		out.Reset()
		return n
	}
	d := &Dispatcher{}
	for range 5 {
		d.pressured("pressed-board", pressureElevated)
	}
	d.pressured("other-pressed-board", pressureElevated)
	if n := logged("starts one task at a time"); n != 2 {
		t.Errorf("elevated pressure logged %d times across 2 boards, want 2", n)
	}
	d.pressured("pressed-board", pressureCritical)
	d.pressured("pressed-board", pressureCritical)
	if n := logged("the board pressed-board does not start tasks"); n != 1 {
		t.Errorf("critical pressure logged %d times, want 1", n)
	}
	d.pressured("pressed-board", "")
	if n := logged("pressed-board"); n != 0 {
		t.Errorf("cleared pressure logged %d times, want 0", n)
	}
	d.pressured("pressed-board", pressureElevated)
	if n := logged("the board pressed-board starts one task at a time"); n != 1 {
		t.Errorf("re-entered elevated pressure logged %d times, want 1", n)
	}
	d.sized(8)
	d.sized(8)
	d.sized(0)
	d.sized(8)
	if n := logged("tasks at once"); n != 0 {
		t.Errorf("initial or restored memory cap logged %d times, want 0", n)
	}
	d.sized(4)
	if n := logged("at most 4 tasks at once, not 8"); n != 1 {
		t.Errorf("resized memory cap logged %d times, want 1", n)
	}
}

// Verify that a crash fingerprint turns each digit run into one '#' exactly as replacing \d+ does, after lowercasing and cutting the
// text to printLength.
func TestFingerprintFoldsDigitRuns(t *testing.T) {
	runs := regexp.MustCompile(`\d+`)
	for _, text := range []string{"", "7", "Exit 137 after 2.5s", "pid 12 34 5678x9", "  Worker 0042 crashed  ", "٣ arabic digit stays",
		"bad \xff byte 12", strings.Repeat("a1", 60), "1" + strings.Repeat(" ", 80) + "2"} {
		want := strings.TrimSpace(runs.ReplaceAllString(strings.ToLower(strs.Head(text, printLength)), "#"))
		if got := fingerprint(text); got != want {
			t.Errorf("fingerprint(%q) = %q, want %q", text, got, want)
		}
	}
}
