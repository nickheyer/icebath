// Package wheel computes scroll step distances for mouse wheel events: configured base speed,
// 1:1 tracking on native terminals, decaying step acceleration on xterm.js, and 1-row fine stepping with modifiers.
package wheel

import (
	"math"
	"os"
	"sync/atomic"
	"time"
)

// Wheel pacing constants in milliseconds and rows.
const (
	accelStep      = 0.3
	decayHalfLife  = 150
	burst          = 5
	decayCapSlow   = 3
	decayIdle      = 500
	fineFrame      = 16
	fineStickiness = 80
)

// speed stores the configured rows-per-step speed as atomic float64 bits, zero until SetSpeed runs, which stands for 1.
var speed atomic.Uint64

// SetSpeed sets the base rows per step for all wheels (defaulting to 1 if <= 0 or NaN).
func SetSpeed(rows float64) {
	if rows <= 0 || math.IsNaN(rows) {
		rows = 1
	}
	speed.Store(math.Float64bits(rows))
}

// Speed returns the configured base rows per step.
func Speed() float64 {
	if bits := speed.Load(); bits != 0 {
		return math.Float64frombits(bits)
	}
	return 1
}

// Wheel tracks per-view mouse wheel scrolling state.
type Wheel struct {
	at   float64
	mult float64
	dir  int
	// xterm indicates xterm.js pacing; frac tracks sub-row remainder across steps.
	xterm bool
	frac  float64
	// base caches the last read Speed().
	base float64
	// fine tracks modifier-pressed 1-row-per-frame stepping state.
	fine              bool
	fineDir           int
	fineAt, fineMoved float64
}

// xtermTold records whether the terminal version response identified xterm.js.
var xtermTold atomic.Bool

// Xterm enables xterm.js scroll pacing for all wheels on subsequent steps.
func Xterm() {
	xtermTold.Store(true)
}

// New creates a Wheel initialized for the current terminal (using xterm.js pacing for VS Code or reported xterm.js).
func New() *Wheel {
	w := &Wheel{xterm: os.Getenv("TERM_PROGRAM") == "vscode" || xtermTold.Load()}
	w.rest()
	return w
}

// rest resets wheel acceleration and fractional remainder to the current base speed.
func (w *Wheel) rest() {
	w.base = Speed()
	w.mult, w.frac = w.base, 0
}

// Step computes the signed row delta for a scroll event in direction dir at timestamp now.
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

// fineStep returns 1 row per frame while a modifier is active or within fineStickiness.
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

// nativeStep tracks native terminal scrolling 1:1 at base speed so OS trackpad momentum is not amplified.
func (w *Wheel) nativeStep(dir int, at float64) int {
	gap := at - w.at
	if dir != w.dir || gap > decayIdle {
		w.frac = 0
	}
	w.dir, w.at = dir, at
	return w.whole(w.base)
}

// whole returns the integer row count and stores any fractional remainder in w.frac.
func (w *Wheel) whole(rows float64) int {
	total := rows + w.frac
	n := math.Floor(total)
	w.frac = total - n
	return int(n)
}

// xtermStep computes decayed acceleration for xterm.js wheel events.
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

// sign returns -1 for negative dir and 1 otherwise.
func sign(dir int) int {
	if dir < 0 {
		return -1
	}
	return 1
}
