package app

import (
	"image"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// pointerFor is how long the pointer remains a gaze target after moving.
const pointerFor = 4 * time.Second

// lookable reports whether state allows head-tracking instead of a mood animation.
func lookable(state pet.State) bool {
	return state == pet.Idle || state == pet.Waiting || state == pet.Review
}

// canLook reports whether head-tracking is enabled, allowed by state, and supported by the sheet.
func (c *companion) canLook(state pet.State) bool {
	return c.set.look && lookable(state) && c.ways >= pet.Directions
}

// turn advances the pet's head toward the active point of interest, returning a Look frame index or -1 for mood animations.
func (c *companion) turn(state pet.State, a tui.Activity, doing bool) int {
	if !c.canLook(state) {
		c.head = -1
		return c.head
	}
	to, ok := c.lookAt(a, doing)
	if to == pet.Front && c.ways <= pet.Front {
		to = pet.Rest
	}
	from := c.head
	switch {
	case !ok && (from < 0 || from == pet.Rest || from == pet.Front):
		c.head = -1
	case !ok:
		c.head = pet.Turn(from, pet.Rest)
	case from < 0:
		c.head = pet.Rest
	case to == pet.Front && from == pet.Rest, to == pet.Front && from == pet.Front:
		c.head = pet.Front
	case to == pet.Front:
		c.head = pet.Turn(from, pet.Rest)
	case from == pet.Front:
		c.head = pet.Rest
	default:
		c.head = pet.Turn(from, to)
	}
	return c.head
}

// lookAt returns the direction from the pet toward the highest-priority target (pointer, waiting prompt, toast, or activity spot),
// pet.Front if over the pet, or false if none.
func (c *companion) lookAt(a tui.Activity, doing bool) (int, bool) {
	l := c.shown
	if !c.seat.ok || !c.inset.shown || l == nil {
		return 0, false
	}
	// Compute the pet box including padding and border.
	box := wm.Box{X: c.seat.x + c.inset.x, Y: c.seat.y + c.inset.y, W: l.cols + 2*(1+boxPadX), H: l.rows + 2*(1+boxPadY)}
	m := c.kit.WM
	x, y, moved, pointed := m.Pointer()
	toasts, toasted := m.ToastRegion()
	var at image.Point
	switch {
	case pointed && time.Since(moved) < pointerFor:
		at = image.Pt(x, y)
	case doing && a.Waiting && a.Spotted:
		at = a.Spot
	case toasted:
		at = image.Pt(toasts.X+toasts.W/2, toasts.Y+toasts.H/2)
	case doing && a.Spotted:
		at = a.Spot
	default:
		return 0, false
	}
	if inside(wm.Box{X: at.X, Y: at.Y, W: 1, H: 1}, box) {
		return pet.Front, true
	}
	cw, ch := c.kit.Env.Graphics.Cell()
	if cw <= 0 || ch <= 0 {
		cw, ch = 1, 2
	}
	// Double cell coordinates so box and target centers remain integers.
	dx, dy := (2*at.X+1)-(2*box.X+box.W), (2*at.Y+1)-(2*box.Y+box.H)
	return pet.Direction(float64(dx*cw), float64(dy*ch)), true
}

// lookWords returns the head-tracking status text for /pet info.
func (c *companion) lookWords() string {
	switch {
	case c.ways < pet.Directions:
		return "off (sheet has no looking poses)"
	case !c.set.look:
		return "off"
	}
	return "on"
}
