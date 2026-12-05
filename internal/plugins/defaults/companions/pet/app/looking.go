package app

import (
	"image"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// pointerFor is how long the pointer stays worth a look after it last moved.
const pointerFor = 4 * time.Second

// lookable reports whether the mood lets the pet look at something: idle, waiting on the user, or reviewing. The other moods keep their
// own moves.
func lookable(state pet.State) bool {
	return state == pet.Idle || state == pet.Waiting || state == pet.Review
}

// canLook reports whether the pet may turn its head in the mood: looking around is on, the mood allows it, and the sheet has the looking
// poses.
func (c *companion) canLook(state pet.State) bool {
	return c.set.look && lookable(state) && c.ways >= pet.Directions
}

// turn returns the Look frame that the head shows this beat, and -1 for the mood's moves. While the pet may look, the head turns one step
// toward what is worth a look, through Rest to the frame facing front when that lies over the pet itself. Once nothing is worth a look,
// the head turns one step back toward Rest and then the mood's moves resume. A mood with its own moves ends a look at once, and a sheet
// without looking poses never looks.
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

// lookAt returns the direction from the pet toward the current point of interest, pet.Front for a point over the pet itself, and false for
// nothing or a hidden pet: the pointer while it moved recently, otherwise the waiting approval or question, otherwise a visible toast,
// otherwise the session's activity spot in the window.
func (c *companion) lookAt(a tui.Activity, doing bool) (int, bool) {
	l := c.shown
	if !c.seat.ok || !c.inset.shown || l == nil {
		return 0, false
	}
	// The box is the pet's frame inside its padding and its border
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
	// The cells are doubled, so the box's middle and the target cell's middle stay whole numbers
	dx, dy := (2*at.X+1)-(2*box.X+box.W), (2*at.Y+1)-(2*box.Y+box.H)
	return pet.Direction(float64(dx*cw), float64(dy*ch)), true
}

// lookWords returns whether the shown pet looks around, for /pet info.
func (c *companion) lookWords() string {
	switch {
	case c.ways < pet.Directions:
		return "off because its sheet has no looking poses"
	case !c.set.look:
		return "off"
	}
	return "on"
}
