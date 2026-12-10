package dispatch

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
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
