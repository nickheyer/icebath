// Package wheel works out how far a step of the mouse wheel scrolls a view: the rows of one step the settings give, a step that follows
// close on the one before scrolling further, a mechanical wheel told by its bounce scrolling by larger steps until it rests, a terminal
// built on xterm.js, whose steps come at another pace, by a speed that decays, and a step with a modifier held one row a frame
package wheel

import (
	"math"
	"os"
	"sync/atomic"
	"time"
)

// Pacing of the wheel, in milliseconds and rows: the windows steps are told apart by and the caps the rows of one step grow to
const (
	accelWindow    = 40
	accelStep      = 0.3
	accelMost      = 6
	bounceGapMost  = 200
	modeStep       = 15
	modeCap        = 15
	modeRamp       = 3
	modeIdle       = 1500
	decayHalfLife  = 150
	decayStep      = 5
	burst          = 5
	decayGap       = 80
	decayCapSlow   = 3
	decayCapFast   = 6
	decayIdle      = 500
	burstSteps     = 5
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
	// A turn of direction held back until the next step tells a turn from a bounce of the wheel
	turning bool
	// A mechanical wheel told by its bounce, scrolling by larger steps until it rests, and the steps of a burst so far
	mechanical bool
	bursts     int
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
	w.mult, w.frac, w.mechanical, w.bursts = w.base, 0, false, 0
}

// Rows a step scrolls in its direction, down for a positive dir, now. With a modifier held one row a frame. Zero while a turn of direction
// waits to be told from a bounce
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

// Step on a native terminal: a short ramp for steps close together, and larger steps once a bouncing mechanical wheel is told
func (w *Wheel) nativeStep(dir int, at float64) int {
	if w.mechanical && at-w.at > modeIdle {
		w.mechanical, w.bursts, w.mult = false, 0, w.base
	}
	if w.turning {
		w.turning = false
		if dir != w.dir || at-w.at > bounceGapMost {
			w.dir, w.at, w.mult, w.frac = dir, at, w.base, 0
			return w.whole(w.mult)
		}
		w.mechanical = true
	}
	gap := at - w.at
	if dir != w.dir && w.dir != 0 {
		w.turning, w.at = true, at
		return 0
	}
	w.dir, w.at = dir, at
	if w.mechanical {
		if gap < burst {
			if w.bursts++; w.bursts < burstSteps {
				return 1
			}
			w.mechanical, w.bursts, w.mult = false, 0, w.base
		} else {
			w.bursts = 0
		}
	}
	if w.mechanical {
		decay := math.Pow(0.5, gap/decayHalfLife)
		w.mult = min(max(modeCap, w.base*2), 1+(w.mult-1)*decay+modeStep*decay, w.mult+modeRamp)
		return w.whole(w.mult)
	}
	if gap > accelWindow {
		w.mult = w.base
	} else {
		w.mult = min(max(accelMost, w.base*2), w.mult+accelStep)
	}
	return w.whole(w.mult)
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
		w.mult, w.frac = max(2, w.base), 0
	} else {
		decay := math.Pow(0.5, gap/decayHalfLife)
		most := float64(decayCapFast)
		if gap >= decayGap {
			most = decayCapSlow
		}
		w.mult = min(max(most, w.base), 1+(w.mult-1)*decay+decayStep*decay)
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
