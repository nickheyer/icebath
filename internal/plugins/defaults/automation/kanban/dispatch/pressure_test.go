package dispatch

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// Low memory that holds back the starts of a board is logged when it begins to and when it holds them back otherwise, once for each
// board, however many passes it lasts. The cap on running tasks the memory gives is logged when it changes, not as icebath starts
func TestLowMemoryIsLoggedAsItChangesNotAtEveryPass(t *testing.T) {
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out).Level(zerolog.InfoLevel)
	t.Cleanup(func() { log.Logger = was })
	// Lines logged since last asked that hold the words
	logged := func(words string) int {
		n := 0
		for line := range strings.Lines(out.String()) {
			if strings.Contains(line, words) {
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
		t.Errorf("low memory over five passes of one board and one of another was logged %d times, want once for each board", n)
	}
	d.pressured("pressed-board", pressureCritical)
	d.pressured("pressed-board", pressureCritical)
	if n := logged("the board pressed-board does not start tasks"); n != 1 {
		t.Errorf("memory that became almost full was logged %d times, want once", n)
	}
	d.pressured("pressed-board", "")
	if n := logged("pressed-board"); n != 0 {
		t.Errorf("memory that holds nothing back any more was logged %d times, want none", n)
	}
	d.pressured("pressed-board", pressureElevated)
	if n := logged("the board pressed-board starts one task at a time"); n != 1 {
		t.Errorf("memory low again after it had eased was logged %d times, want once", n)
	}
	d.sized(8)
	d.sized(8)
	d.sized(0)
	d.sized(8)
	if n := logged("tasks at once"); n != 0 {
		t.Errorf("the cap the memory gives as icebath starts, and after a setting gave one, was logged %d times, want none", n)
	}
	d.sized(4)
	if n := logged("at most 4 tasks at once, not 8"); n != 1 {
		t.Errorf("a cap that changed with the memory was logged %d times, want once", n)
	}
}
