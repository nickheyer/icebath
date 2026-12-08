// Package wheel works out how far a step of the mouse wheel scrolls a view: the rows of one step the settings give, smooth 1:1 tracking
// on native terminals (so macOS trackpad bursts that already carry OS momentum are not amplified), a decaying step pace on xterm.js
// terminals, and one row a frame while a modifier is held.
package wheel

import (
	"math"
	"os"
	"sync/atomic"
	"time"
)

// Pacing of the wheel, in milliseconds and rows
const (
	accelStep      = 0.3
	decayHalfLife  = 150
	burst          = 5
	decayCapSlow   = 3
	decayIdle      = 500
	fineFrame      = 16
	fineStickiness = 80
)

// Rows of one step before any speeding up, as Scroll speed says, kept as the bits of a float
var speed atomic.Uint64

func init() {
	speed.Store(math.Float64bits(1))
}

// Sets the rows of one step of every wheel from its next step on, one for a number not above zero
func SetSpeed(rows float64) {
	if rows <= 0 || math.IsNaN(rows) {
		rows = 1
	}
	speed.Store(math.Float64bits(rows))
}

// Rows of one step before any speeding up
func Speed() float64 {
	return math.Float64frombits(speed.Load())
}

// How the steps of the wheel over one view have come so far
type Wheel struct {
	at   float64
	mult float64
	dir  int
	// The terminal is built on xterm.js, and the part of a row carried to its next step
	xterm bool
	frac  float64
	// Rows of one step this wheel was last set to, the speed of the settings as it was
	base float64
	// The wheel turned with a modifier held, one row a frame, and when it last moved
	fine              bool
	fineDir           int
	fineAt, fineMoved float64
}

// The terminal the process runs in said it is built on xterm.js, answering the query of its version
var xtermTold atomic.Bool

// Takes that the terminal is built on xterm.js, as its answer to the query of its version says, for every wheel from its next step on
func Xterm() {
	xtermTold.Store(true)
}

// A wheel at rest for the terminal the process runs in: one built on xterm.js where TERM_PROGRAM names Visual Studio Code, or the terminal
// said so of itself
func New() *Wheel {
	w := &Wheel{xterm: os.Getenv("TERM_PROGRAM") == "vscode" || xtermTold.Load()}
	w.rest()
	return w
}

// Back to the rows of one step, as the settings give them now
func (w *Wheel) rest() {
	w.base = Speed()
	w.mult, w.frac = w.base, 0
}

// Rows a step scrolls in its direction, down for a positive dir, now. With a modifier held one row a frame.
func (w *Wheel) Step(dir int, modifier bool, now time.Time) int {
	at := float64(now.UnixMicro()) / 1000
	if !w.xterm && xtermTold.Load() {
		w.xterm = true
		w.rest()
	}
	if base := Speed(); base != w.base {
		w.rest()
	}
	if rows, fine := w.fineStep(dir, modifier, at); fine {
		return rows * sign(dir)
	}
	if w.xterm {
		return w.xtermStep(dir, at) * sign(dir)
	}
	return w.nativeStep(dir, at) * sign(dir)
}

// One row a frame while a modifier is held or was a moment ago. false once it is not
func (w *Wheel) fineStep(dir int, modifier bool, at float64) (int, bool) {
	if !modifier && at-w.fineAt >= fineStickiness {
		w.fine = false
		return 0, false
	}
	w.fine, w.fineAt = true, at
	if dir == w.fineDir && at-w.fineMoved < fineFrame {
		return 0, true
	}
	w.fineDir, w.fineMoved = dir, at
	return 1, true
}

// Step on a native terminal: smooth 1:1 tracking with w.base so macOS trackpad bursts (which already carry OS momentum and acceleration)
// are never multiplied into sudden jumps.
func (w *Wheel) nativeStep(dir int, at float64) int {
	gap := at - w.at
	if dir != w.dir || gap > decayIdle {
		w.frac = 0
	}
	w.dir, w.at = dir, at
	return w.whole(w.base)
}

// Whole rows of a step of the rows given, the part of a row left carried to the next step, so a speed under one row a step still scrolls
func (w *Wheel) whole(rows float64) int {
	total := rows + w.frac
	n := math.Floor(total)
	w.frac = total - n
	return int(n)
}

// Step on a terminal built on xterm.js: a speed that decays with the gap between steps, the part of a row carried to the next
func (w *Wheel) xtermStep(dir int, at float64) int {
	gap, same := at-w.at, dir == w.dir
	w.at, w.dir = at, dir
	if same && gap < burst {
		return 1
	}
	if !same || gap > decayIdle {
		w.mult, w.frac = max(1, w.base), 0
	} else {
		decay := math.Pow(0.5, gap/decayHalfLife)
		w.mult = min(max(float64(decayCapSlow), w.base), 1+(w.mult-1)*decay+accelStep*decay)
	}
	return w.whole(w.mult)
}

// One for down, minus one for up
func sign(dir int) int {
	if dir < 0 {
		return -1
	}
	return 1
}
