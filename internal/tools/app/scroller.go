package app

import (
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Scroller scrolls a block of rows inside a window beside the kit's scrollbar, which sits in the rail at the block's right edge. It keeps
// the first visible row, the last laid scrollbar and block position, and the scrollbar's grip, which keeps the thumb through a drag and
// lights the bar part under the pointer. Painting, scrolling and the window's mouse messages all read these same numbers.
type Scroller struct {
	top  int
	bar  render.Scrollbar
	grip render.Grip
	// x and y are the block's first card cell, w is the block's width with the rail, and h is the block's height, as last laid. laid is
	// false until the block is laid, and after Hide. railed is false while the block is too narrow for a rail.
	x, y, w, h   int
	laid, railed bool
	side         render.Scrolled
}

// Lay returns the block's h visible rows: the body rows from the first visible row, each fitted to the columns before the rail, and the
// scrollbar's cell in the block's last column. The scrollbar is h rows tall, its caps show the paging chords up and down, and its track
// ticks the given marks, which are body rows. The block is w columns wide with its rail, and its first cell is the card cell x, y. The first
// visible row stays where it was unless the body no longer reaches past it.
func (s *Scroller) Lay(body []string, x, y, w, h int, up, down string, marks []int, t theme.Theme) []string {
	return s.LayUnder(nil, body, x, y, w, h, up, down, marks, t)
}

// LayUnder lays the block like Lay under head rows that never scroll: the head first, then visible body rows from the first visible row.
// The scrollbar spans the full block, the head rows included, so even a block that shows one body row has both caps.
func (s *Scroller) LayUnder(head, body []string, x, y, w, visible int, up, down string, marks []int, t theme.Theme) []string {
	shown := s.window(head, body, x, y, w, visible, up, down, marks)
	s.railed = true
	return s.side.Lay(s.bar, shown, w, t)
}

// Bare returns the block's h visible rows like Lay, each body row fitted to the block's w columns, for a block too narrow for a rail. The
// block scrolls by the keys and the wheel, and a press never lands on a scrollbar.
func (s *Scroller) Bare(body []string, x, y, w, h int) []string {
	return s.BareUnder(nil, body, x, y, w, h)
}

// BareUnder returns the block's rows like LayUnder, the head and then visible rows of body, with no rail.
func (s *Scroller) BareUnder(head, body []string, x, y, w, visible int) []string {
	shown := s.window(head, body, x, y, w, visible, "", "", nil)
	s.railed = false
	for i := range shown {
		shown[i] = render.Fit(shown[i], w)
	}
	return shown
}

// window keeps the block's numbers and position for its head and visible body rows, and returns the head followed by the visible body
// rows, padded with blank rows to the block's height.
func (s *Scroller) window(head, body []string, x, y, w, visible int, up, down string, marks []int) []string {
	visible = max(visible, 0)
	h := len(head) + visible
	s.top = min(max(s.top, 0), max(len(body)-visible, 0))
	s.bar = s.grip.On(render.Scrollbar{Height: h, Total: len(body), Offset: s.top, Visible: visible, Marks: marks, Up: up, Down: down})
	s.x, s.y, s.w, s.h, s.laid = x, y, w, h, true
	shown := make([]string, 0, h)
	shown = append(append(shown, head...), body[min(s.top, len(body)):min(s.top+visible, len(body))]...)
	for len(shown) < h {
		shown = append(shown, "")
	}
	return shown
}

// Place moves the block's first cell to the card cell x, y, for a block laid before the card knew where the block goes.
func (s *Scroller) Place(x, y int) { s.x, s.y = x, y }

// Row returns the block's first card row, as last laid or placed.
func (s *Scroller) Row() int { return s.y }

// Hide notes that the block is not shown, so no press, drag, pointer or wheel reaches it until it is laid again.
func (s *Scroller) Hide() {
	s.laid = false
	s.grip.Drop()
}

// Top returns the first visible row, as last laid or scrolled.
func (s *Scroller) Top() int { return s.top }

// Reveal scrolls just enough to show the rows from first to last, both included, in a view h rows tall. When they are more than h rows, it
// shows first. The next lay keeps the move within the body's rows.
func (s *Scroller) Reveal(first, last, h int) {
	top := s.top
	if last >= top+h {
		top = last - h + 1
	}
	if first < top {
		top = first
	}
	s.top = max(top, 0)
}

// Scrolls reports whether the block's rows ran past the rows it showed when it was last laid.
func (s *Scroller) Scrolls() bool { return s.laid && s.bar.Scrolls() }

// Bar returns the scrollbar as last laid.
func (s *Scroller) Bar() render.Scrollbar { return s.bar }

// On reports whether the card cell x, y lies on the block as last laid.
func (s *Scroller) On(x, y int) bool {
	return s.laid && x >= s.x && x < s.x+s.w && y >= s.y && y < s.y+s.h
}

// OnRail reports whether the card cell x, y lies on the block's rail as last laid.
func (s *Scroller) OnRail(x, y int) bool {
	return s.railed && s.On(x, y) && x >= s.x+s.w-space.Rail
}

// Grabs reports whether a press on the card cell x, y grabs the thumb: the cell lies on the rail beside the track while the rows scroll, so
// the drag that follows moves the thumb rather than sweeping text.
func (s *Scroller) Grabs(x, y int) bool {
	return s.OnRail(x, y) && s.bar.OnTrack(y-s.y)
}

// Page returns the rows that a page moves: the visible rows less one, which stays visible across the move.
func (s *Scroller) Page() int { return max(s.bar.Visible-1, 1) }

// Scroll moves the visible rows by n rows, negative toward the start, and reports whether they moved.
func (s *Scroller) Scroll(n int) bool { return s.ScrollTo(s.top + n) }

// ScrollTo shows the rows from the given row, as far as the rows reach, and reports whether the visible rows moved.
func (s *Scroller) ScrollTo(top int) bool {
	before := s.top
	s.top = min(max(top, 0), max(s.bar.Total-s.bar.Visible, 0))
	s.bar.Offset = s.top
	return s.top != before
}

// Press carries out a left press on the card cell x, y and reports whether it landed on the rail. A cap pages, and the track grabs the
// thumb. A press beside the thumb moves the thumb under the pointer immediately.
func (s *Scroller) Press(x, y int) bool {
	if !s.OnRail(x, y) {
		return false
	}
	switch hit, at := s.grip.Press(s.bar, y-s.y); hit {
	case render.ScrollPageUp:
		s.Scroll(-s.Page())
	case render.ScrollPageDown:
		s.Scroll(s.Page())
	case render.ScrollJump:
		s.ScrollTo(at)
	}
	s.bar = s.grip.On(s.bar)
	return true
}

// Drag moves the grabbed thumb so its grabbed row is on the card row y, wherever the pointer is across, and reports whether the thumb is
// grabbed. pressed is false when the pointer moved without a button down, which releases the thumb because its release was missed.
func (s *Scroller) Drag(y int, pressed bool) bool {
	at, held := s.grip.Drag(s.bar, y-s.y, pressed)
	if held {
		s.ScrollTo(at)
	}
	s.bar = s.grip.On(s.bar)
	return held
}

// Holding reports whether the thumb is grabbed for a drag.
func (s *Scroller) Holding() bool { return s.grip.Holding() }

// Release releases the grabbed thumb and reports whether the thumb was grabbed.
func (s *Scroller) Release() bool {
	held := s.grip.Release()
	s.bar = s.grip.On(s.bar)
	return held
}

// Hover puts the pointer on the card cell x, y, and reports whether the part of the scrollbar that lights changed, which is the only case
// in which the block has to be drawn again. A cell off the rail, such as -1, -1 for a pointer that left the card, puts the pointer off the
// bar.
func (s *Scroller) Hover(x, y int) bool {
	changed := s.grip.Hover(s.bar, y-s.y, s.OnRail(x, y))
	s.bar = s.grip.On(s.bar)
	return changed
}
