// Package wheel computes how far each mouse wheel step scrolls a view: the rows per step from the settings, smooth 1:1 tracking on native
// terminals (so macOS trackpad bursts that already carry OS momentum are not amplified), a decaying step pace on xterm.js terminals, and
// one row per frame while a modifier is held.
package wheel

import (
	"math"
	"os"
	"sync/atomic"
	"time"
)

// The wheel pacing constants measure times in milliseconds and distances in rows.
const (
	accelStep      = 0.3
	decayHalfLife  = 150
	burst          = 5
	decayCapSlow   = 3
	decayIdle      = 500
	fineFrame      = 16
	fineStickiness = 80
)

// speed stores the rows per step before any acceleration, from the Scroll speed setting, as float64 bits.
var speed atomic.Uint64

func init() {
	speed.Store(math.Float64bits(1))
}

// SetSpeed sets the rows per step for every wheel, starting with the next step. A value at or below zero, or NaN, sets one row.
func SetSpeed(rows float64) {
	if rows <= 0 || math.IsNaN(rows) {
		rows = 1
	}
	speed.Store(math.Float64bits(rows))
}

// Speed returns the rows per step before any acceleration.
func Speed() float64 {
	return math.Float64frombits(speed.Load())
}

// Wheel tracks the wheel steps over one view so far.
type Wheel struct {
	at   float64
	mult float64
	dir  int
	// xterm reports whether the terminal is built on xterm.js, and frac is the row fraction that carries to the next step
	xterm bool
	frac  float64
	// base is the rows per step that this wheel last read from the settings
	base float64
	// fine reports whether the wheel turns with a modifier held and moves one row per frame. fineAt is the last fine step time, and
	// fineDir and fineMoved record the direction and time for the last row moved
	fine              bool
	fineDir           int
	fineAt, fineMoved float64
}

// xtermTold reports whether the terminal that runs the process reported an xterm.js build in its answer to the version query.
var xtermTold atomic.Bool

// Xterm records that the terminal reported an xterm.js build in its answer to the version query. Every wheel uses xterm.js pacing
// starting with its next step.
func Xterm() {
	xtermTold.Store(true)
}

// New returns an idle wheel for the terminal that runs the process. The wheel uses xterm.js pacing when TERM_PROGRAM is vscode, which
// marks the Visual Studio Code terminal, or when the terminal reported an xterm.js build.
func New() *Wheel {
	w := &Wheel{xterm: os.Getenv("TERM_PROGRAM") == "vscode" || xtermTold.Load()}
	w.rest()
	return w
}

// rest resets the wheel to the current rows per step from the settings and drops the carried row fraction.
func (w *Wheel) rest() {
	w.base = Speed()
	w.mult, w.frac = w.base, 0
}

// Step returns how many rows a step at time now scrolls, signed like dir: a positive dir scrolls down and a negative dir scrolls up.
// While a modifier is held, the wheel scrolls one row per frame.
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

// fineStep scrolls one row per frame while a modifier is held or was held a moment ago. It returns false when fine mode ends.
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

// nativeStep scrolls a step on a native terminal with smooth 1:1 tracking at w.base, so macOS trackpad bursts (which already carry OS
// momentum and acceleration) are never multiplied into sudden jumps.
func (w *Wheel) nativeStep(dir int, at float64) int {
	gap := at - w.at
	if dir != w.dir || gap > decayIdle {
		w.frac = 0
	}
	w.dir, w.at = dir, at
	return w.whole(w.base)
}

// whole adds the carried row fraction to rows, returns the whole rows, and carries the leftover fraction to the next step, so a speed
// under one row per step still scrolls.
func (w *Wheel) whole(rows float64) int {
	total := rows + w.frac
	n := math.Floor(total)
	w.frac = total - n
	return int(n)
}

// xtermStep scrolls a step on an xterm.js terminal at a speed that decays with the gap between steps, and carries the row fraction to the
// next step.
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

// sign returns -1 for a negative dir, which scrolls up, and 1 for any other dir, which scrolls down.
func sign(dir int) int {
	if dir < 0 {
		return -1
	}
	return 1
}
