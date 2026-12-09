// Spring driven scalars and rectangles for terminal motion
package anim

import (
	"math"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/harmonica"
)

const (
	// Angular frequency that settles most moves in about a third of a second
	DefaultFrequency = 13.0
	// Damping ratio that overshoots slightly before coming to rest
	DefaultDamping = 0.8
	restPos        = 0.05
	restVel        = 0.6
	// Rest of a position in terminal cells: within half a cell it already shows its target, so its tail would only spend frames, and one
	// that creeps the last cell late reads as a stutter
	cellRestPos = 0.5
	cellRestVel = 4.0
	// Angular frequency of layout moves, settled in about a quarter second without overshoot, which in whole cells reads as a twitch
	layoutFrequency = 16.0
)

// Spring sets how fast a spring responds and how much it bounces. Each preset is named for the motion it gives
type Spring struct {
	Frequency float64
	Damping   float64
}

var (
	// Chrome that keeps up with the hand, settled in a quarter second without overshoot
	Snappy = Spring{Frequency: 18, Damping: 1}
	// Fades and veils that ease in without a bounce, quick enough that a fade over the whole screen takes few frames
	Gentle = Spring{Frequency: 16, Damping: 1}
	// Refusals that swing a few times before resting
	Rattle = Spring{Frequency: 36, Damping: 0.2}
)

// Scalar that eases toward its target with damped spring motion
type Value struct {
	Pos       float64
	Vel       float64
	Target    float64
	Frequency float64
	Damping   float64
}

// Builds a resting scalar with the default spring parameters
func NewValue(v float64) Value {
	return Value{Pos: v, Target: v, Frequency: DefaultFrequency, Damping: DefaultDamping}
}

// Builds a resting scalar that moves with the spring
func NewValueWith(v float64, s Spring) Value {
	out := NewValue(v)
	out.Use(s)
	return out
}

// Switches the motion to the spring without disturbing the position
func (v *Value) Use(s Spring) { v.Frequency, v.Damping = s.Frequency, s.Damping }

// Retargets the motion while keeping the current position and velocity
func (v *Value) Set(target float64) { v.Target = target }

// Adds velocity so the scalar overshoots and springs back to its target
func (v *Value) Kick(impulse float64) { v.Vel += impulse }

// Jumps straight to the target and stops
func (v *Value) Snap() { v.Pos, v.Vel = v.Target, 0 }

// Advances the spring by dt seconds and reports whether it is still moving
func (v *Value) Step(dt float64) bool {
	if v.Settled() {
		v.Pos, v.Vel = v.Target, 0
		return false
	}
	s := harmonica.NewSpring(dt, v.Frequency, v.Damping)
	v.Pos, v.Vel = s.Update(v.Pos, v.Vel, v.Target)
	if v.Settled() {
		v.Pos, v.Vel = v.Target, 0
		return false
	}
	return true
}

// Reports whether position and velocity are both inside the rest tolerance
func (v Value) Settled() bool {
	return math.Abs(v.Pos-v.Target) < restPos && math.Abs(v.Vel) < restVel
}

// Advances a position in terminal cells by dt seconds, resting once it shows its target and has all but stopped, and reports whether it
// is still moving
func (v *Value) StepCells(dt float64) bool {
	if v.Step(dt) && (math.Abs(v.Pos-v.Target) >= cellRestPos || math.Abs(v.Vel) >= cellRestVel) {
		return true
	}
	v.Pos, v.Vel = v.Target, 0
	return false
}

// Advances a value by dt seconds and reports whether it is still moving. The caller draws the value at levels steps per unit, such as a
// fade drawn in a few shades or a slide fraction drawn in whole cells. The value rests as soon as it shows its target step on the way
// there. StepLevels suits springs that do not overshoot: such a spring never leaves the target step after it reaches that step, so no
// frames go to a tail that draws nothing new
func (v *Value) StepLevels(dt, levels float64) bool {
	if !v.Step(dt) {
		return false
	}
	if gap := v.Target - v.Pos; math.Abs(gap)*levels < cellRestPos && v.Vel*gap >= 0 {
		v.Pos, v.Vel = v.Target, 0
		return false
	}
	return true
}

// Box with edges that animate independently on size springs that never overshoot
type Rect struct {
	X, Y, W, H Value
}

// Builds a resting rectangle in cells with critically damped edges, so a card never overshoots its place by a cell and comes back
func NewRect(x, y, w, h float64) Rect {
	layout := Spring{Frequency: layoutFrequency, Damping: 1}
	return Rect{X: NewValueWith(x, layout), Y: NewValueWith(y, layout), W: NewValueWith(w, layout), H: NewValueWith(h, layout)}
}

// Retargets all four edges
func (r *Rect) Set(x, y, w, h float64) {
	r.X.Set(x)
	r.Y.Set(y)
	r.W.Set(w)
	r.H.Set(h)
}

// Jumps every edge straight to its target
func (r *Rect) Snap() {
	r.X.Snap()
	r.Y.Snap()
	r.W.Snap()
	r.H.Snap()
}

// Advances every edge by dt seconds, each resting once it shows its target, and reports whether any is still moving
func (r *Rect) Step(dt float64) bool {
	x := r.X.StepCells(dt)
	y := r.Y.StepCells(dt)
	w := r.W.StepCells(dt)
	h := r.H.StepCells(dt)
	return x || y || w || h
}

// Current box rounded to whole cells, the far edges rounded on their own so neither side jitters
func (r Rect) Cells() (x, y, w, h int) {
	return cells(r.X.Pos, r.Y.Pos, r.W.Pos, r.H.Pos)
}

// Destination box rounded to whole cells
func (r Rect) Target() (x, y, w, h int) {
	return cells(r.X.Target, r.Y.Target, r.W.Target, r.H.Target)
}

// Largest remaining gap between any edge and its target
func (r Rect) Distance() float64 {
	d := math.Abs(r.X.Pos - r.X.Target)
	d = math.Max(d, math.Abs(r.Y.Pos-r.Y.Target))
	d = math.Max(d, math.Abs(r.W.Pos-r.W.Target))
	return math.Max(d, math.Abs(r.H.Pos-r.H.Target))
}

func cells(x, y, w, h float64) (int, int, int, int) {
	x0, y0 := round(x), round(y)
	return x0, y0, max(0, round(x+w)-x0), max(0, round(y+h)-y0)
}

func round(f float64) int { return int(math.Round(f)) }

// Delivered once per animation frame with the seconds elapsed since the previous frame
type FrameMsg struct {
	At  time.Time
	DT  float64
	id  uint64
	gen uint64
}

// Schedules frames quickly while motion is active and slowly while the screen is idle
type Clock struct {
	Active int
	Idle   int
	id     uint64
	gen    uint64
	last   time.Time
}

var clockIDs atomic.Uint64

// Builds a clock with the given active and idle frame rates. An active rate under 1 runs at 60 frames per second, and an idle rate of zero
// or less disables idle frames
func NewClock(active, idle int) Clock {
	if active < 1 {
		active = 60
	}
	if idle < 0 {
		idle = 0
	}
	return Clock{Active: active, Idle: idle, id: clockIDs.Add(1)}
}

// Requests a frame immediately and invalidates any frame already pending
func (c *Clock) Wake() tea.Cmd { return c.schedule(time.Millisecond) }

// Schedules the following frame at the active or idle rate, or nil when that rate is zero
func (c *Clock) Next(active bool) tea.Cmd {
	fps := c.Idle
	if active {
		fps = c.Active
	}
	if fps <= 0 {
		return nil
	}
	return c.schedule(time.Second / time.Duration(fps))
}

// Stamps a frame with its delta time, rejecting frames from stale schedules or other clocks
func (c *Clock) Accept(msg FrameMsg) (FrameMsg, bool) {
	if msg.id != c.id || msg.gen != c.gen {
		return msg, false
	}
	dt := 1 / float64(c.Active)
	if !c.last.IsZero() {
		dt = msg.At.Sub(c.last).Seconds()
	}
	dt = min(max(dt, 1.0/240), 1.0/15)
	c.last = msg.At
	msg.DT = dt
	return msg, true
}

func (c *Clock) schedule(d time.Duration) tea.Cmd {
	c.gen++
	id, gen := c.id, c.gen
	return tea.Tick(d, func(t time.Time) tea.Msg {
		return FrameMsg{At: t, id: id, gen: gen}
	})
}
