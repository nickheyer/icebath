package app

import (
	"image"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How long the pointer stays worth a look after it last moved
const pointerFor = 4 * time.Second

// Whether the pet is at rest in the mood and may look at something: idle, waiting on the user, or reviewing. The other moods keep their
// own moves
func lookable(state pet.State) bool {
	return state == pet.Idle || state == pet.Waiting || state == pet.Review
}

// Frame of Look the head shows this beat, -1 for the moves of the mood: while the pet may look and its sheet holds the ways it looks, a
// step toward what is worth a look, through Rest to the frame facing front when that lies over the pet itself. Once nothing is, a step
// back toward Rest and then the moves of the mood again. A mood with moves of its own ends a look at once, and a sheet of the first layout
// never looks
func (c *companion) turn(state pet.State, a tui.Activity, doing bool) int {
	if !c.set.look || !lookable(state) || c.ways < pet.Directions {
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

// Direction from the pet toward what is worth a look now, pet.Front for what lies over the pet itself, false for nothing or a pet not
// drawn: the pointer while it moved lately, otherwise the approval or the question that waits, otherwise a toast that shows, otherwise
// where the session does what it does, as the window says
func (c *companion) lookAt(a tui.Activity, doing bool) (int, bool) {
	l := c.shown
	if !c.seat.ok || !c.inset.shown || l == nil {
		return 0, false
	}
	box := wm.Box{X: c.seat.x + c.inset.x, Y: c.seat.y + c.inset.y, W: l.cols + 4, H: l.rows + 2}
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
	// Twice the cells, so the middle of the box and of the cell looked at stay whole
	dx, dy := (2*at.X+1)-(2*box.X+box.W), (2*at.Y+1)-(2*box.Y+box.H)
	return pet.Direction(float64(dx*cw), float64(dy*ch)), true
}

// Whether the pet shown can look around, in words, as the Pets screen and /pet info say it
func (c *companion) lookWords() string {
	switch {
	case c.ways < pet.Directions:
		return "no: its sheet holds no ways to look"
	case !c.set.look:
		return "no: turned off in the settings"
	}
	return "toward the pointer and what happens in the window"
}
