// Package anim provides spring-driven scalars and rectangles for terminal motion.
package anim

import (
	"math"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/harmonica"
)

const (
	// DefaultFrequency settles most transitions in roughly a third of a second.
	DefaultFrequency = 13.0
	// DefaultDamping overshoots slightly before settling.
	DefaultDamping = 0.8
	restPos        = 0.05
	restVel        = 0.6
	// cellRestPos and cellRestVel stop cell animations once within half a cell of the target to avoid late single-cell stutter.
	cellRestPos = 0.5
	cellRestVel = 4.0
	// layoutFrequency settles layout transitions in roughly a quarter second without overshoot.
	layoutFrequency = 16.0
)

// Spring configures spring angular frequency and damping ratio.
type Spring struct {
	Frequency float64
	Damping   float64
}

var (
	// Snappy settles responsive UI controls in a quarter second without overshoot.
	Snappy = Spring{Frequency: 18, Damping: 1}
	// Gentle eases fades and overlays without bounce.
	Gentle = Spring{Frequency: 16, Damping: 1}
	// Rattle oscillates briefly before settling (used for rejections).
	Rattle = Spring{Frequency: 36, Damping: 0.2}
)

// Value is a damped-spring scalar.
type Value struct {
	Pos       float64
	Vel       float64
	Target    float64
	Frequency float64
	Damping   float64
}

// NewValue creates a resting Value with default spring parameters.
func NewValue(v float64) Value {
	return Value{Pos: v, Target: v, Frequency: DefaultFrequency, Damping: DefaultDamping}
}

// NewValueWith creates a resting Value configured with spring s.
func NewValueWith(v float64, s Spring) Value {
	out := NewValue(v)
	out.Use(s)
	return out
}

// Use updates the spring parameters without changing Pos or Vel.
func (v *Value) Use(s Spring) { v.Frequency, v.Damping = s.Frequency, s.Damping }

// Set updates Target while preserving Pos and Vel.
func (v *Value) Set(target float64) { v.Target = target }

// Kick adds velocity impulse so the scalar overshoots and springs back.
func (v *Value) Kick(impulse float64) { v.Vel += impulse }

// Snap moves Pos directly to Target and zeroes Vel.
func (v *Value) Snap() { v.Pos, v.Vel = v.Target, 0 }

// Step advances the spring by dt seconds and reports whether it is still moving.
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

// Settled reports whether Pos and Vel are within rest tolerances.
func (v Value) Settled() bool {
	return math.Abs(v.Pos-v.Target) < restPos && math.Abs(v.Vel) < restVel
}

// StepCells advances a cell-space position by dt seconds, snapping once within cell rest tolerances.
func (v *Value) StepCells(dt float64) bool {
	if v.Step(dt) && (math.Abs(v.Pos-v.Target) >= cellRestPos || math.Abs(v.Vel) >= cellRestVel) {
		return true
	}
	v.Pos, v.Vel = v.Target, 0
	return false
}

// StepLevels advances a quantized value (rendered at levels steps per unit) and snaps once it reaches the target step without overshoot.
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

// Rect is a rectangle whose edges animate independently with critically damped springs.
type Rect struct {
	X, Y, W, H Value
}

// NewRect creates a resting Rect in cell units using critically damped edge springs.
func NewRect(x, y, w, h float64) Rect {
	layout := Spring{Frequency: layoutFrequency, Damping: 1}
	return Rect{X: NewValueWith(x, layout), Y: NewValueWith(y, layout), W: NewValueWith(w, layout), H: NewValueWith(h, layout)}
}

// Set updates all four edge targets.
func (r *Rect) Set(x, y, w, h float64) {
	r.X.Set(x)
	r.Y.Set(y)
	r.W.Set(w)
	r.H.Set(h)
}

// Snap moves all edges directly to their targets.
func (r *Rect) Snap() {
	r.X.Snap()
	r.Y.Snap()
	r.W.Snap()
	r.H.Snap()
}

// Step advances all four edges by dt seconds and reports whether any edge is still moving.
func (r *Rect) Step(dt float64) bool {
	x := r.X.StepCells(dt)
	y := r.Y.StepCells(dt)
	w := r.W.StepCells(dt)
	h := r.H.StepCells(dt)
	return x || y || w || h
}

// Cells returns the current rectangle rounded to whole cells without jittering the far edges.
func (r Rect) Cells() (x, y, w, h int) {
	return cells(r.X.Pos, r.Y.Pos, r.W.Pos, r.H.Pos)
}

// Target returns the target rectangle rounded to whole cells.
func (r Rect) Target() (x, y, w, h int) {
	return cells(r.X.Target, r.Y.Target, r.W.Target, r.H.Target)
}

// Distance returns the largest gap between any edge and its target.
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

// FrameMsg delivers the elapsed seconds since the previous animation frame.
type FrameMsg struct {
	At  time.Time
	DT  float64
	id  uint64
	gen uint64
}

// Clock schedules animation frames at Active or Idle rates.
type Clock struct {
	Active int
	Idle   int
	id     uint64
	gen    uint64
	last   time.Time
}

var clockIDs atomic.Uint64

// NewClock creates a Clock; active < 1 defaults to 60 fps and idle <= 0 disables idle ticks.
func NewClock(active, idle int) Clock {
	if active < 1 {
		active = 60
	}
	if idle < 0 {
		idle = 0
	}
	return Clock{Active: active, Idle: idle, id: clockIDs.Add(1)}
}

// Wake requests an immediate frame and invalidates any pending frame.
func (c *Clock) Wake() tea.Cmd { return c.schedule(time.Millisecond) }

// Next schedules the next frame at Active or Idle fps, or returns nil if disabled.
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

// Accept validates msg against this clock and populates DT.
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
