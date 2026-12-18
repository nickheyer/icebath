package app

import (
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Scroller manages vertical scrolling, layout bounds, and scrollbar mouse interaction for a block of rows.
type Scroller struct {
	top  int
	bar  render.Scrollbar
	grip render.Grip
	// Layout bounds from the most recent Lay/Bare call; laid is false before layout or after Hide.
	x, y, w, h   int
	laid, railed bool
	side         render.Scrolled
}

// Lay renders visible rows with a right-edge scrollbar, updating layout bounds and scrollbar state.
func (s *Scroller) Lay(body []string, x, y, w, h int, up, down string, marks []int, t theme.Theme) []string {
	return s.LayUnder(nil, body, x, y, w, h, up, down, marks, t)
}

// LayUnder renders fixed head rows above scrollable body rows with a scrollbar spanning the full height.
func (s *Scroller) LayUnder(head, body []string, x, y, w, visible int, up, down string, marks []int, t theme.Theme) []string {
	shown := s.window(head, body, x, y, w, visible, up, down, marks)
	s.railed = true
	return s.side.Lay(s.bar, shown, w, t)
}

// Bare renders visible rows fitted to width w without a scrollbar rail.
func (s *Scroller) Bare(body []string, x, y, w, h int) []string {
	return s.BareUnder(nil, body, x, y, w, h)
}

// BareUnder renders fixed head rows above scrollable body rows without a scrollbar rail.
func (s *Scroller) BareUnder(head, body []string, x, y, w, visible int) []string {
	shown := s.window(head, body, x, y, w, visible, "", "", nil)
	s.railed = false
	for i := range shown {
		shown[i] = render.Fit(shown[i], w)
	}
	return shown
}

// window updates bounds and scrollbar state and returns the visible slice padded to h rows.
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

// Place updates the block's top-left card coordinates.
func (s *Scroller) Place(x, y int) { s.x, s.y = x, y }

// Row returns the block's top card row.
func (s *Scroller) Row() int { return s.y }

// Hide marks the block hidden and clears any active scrollbar drag.
func (s *Scroller) Hide() {
	s.laid = false
	s.grip.Drop()
}

// Top returns the index of the first visible body row.
func (s *Scroller) Top() int { return s.top }

// Reveal adjusts the scroll offset so rows first..last fit within a viewport of height h.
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

// Scrolls reports whether the laid content overflows the visible height.
func (s *Scroller) Scrolls() bool { return s.laid && s.bar.Scrolls() }

// Bar returns the current scrollbar state.
func (s *Scroller) Bar() render.Scrollbar { return s.bar }

// On reports whether card cell (x, y) is inside the laid block.
func (s *Scroller) On(x, y int) bool {
	return s.laid && x >= s.x && x < s.x+s.w && y >= s.y && y < s.y+s.h
}

// OnRail reports whether card cell (x, y) is on the scrollbar rail.
func (s *Scroller) OnRail(x, y int) bool {
	return s.railed && s.On(x, y) && x >= s.x+s.w-space.Rail
}

// Text returns the columns [from, to) of card row y that hold the block's rows, short of its scrollbar rail, and false when y is
// outside the laid block.
func (s *Scroller) Text(y int) (from, to int, ok bool) {
	if !s.laid || y < s.y || y >= s.y+s.h {
		return 0, 0, false
	}
	to = s.x + s.w
	if s.railed {
		to -= space.Rail
	}
	return s.x, to, true
}

// Grabs reports whether pressing at (x, y) starts a scrollbar thumb drag.
func (s *Scroller) Grabs(x, y int) bool {
	return s.OnRail(x, y) && s.bar.OnTrack(y-s.y)
}

// Page returns the page scroll step size (visible rows minus one overlap row).
func (s *Scroller) Page() int { return max(s.bar.Visible-1, 1) }

// Scroll shifts the viewport by n rows and reports whether the offset changed.
func (s *Scroller) Scroll(n int) bool { return s.ScrollTo(s.top + n) }

// ScrollTo clamps top to valid bounds and reports whether the offset changed.
func (s *Scroller) ScrollTo(top int) bool {
	before := s.top
	s.top = min(max(top, 0), max(s.bar.Total-s.bar.Visible, 0))
	s.bar.Offset = s.top
	return s.top != before
}

// Press handles a left mouse press on the scrollbar rail and reports whether it hit.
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

// Drag updates the scroll offset while dragging the thumb, releasing if pressed is false.
func (s *Scroller) Drag(y int, pressed bool) bool {
	at, held := s.grip.Drag(s.bar, y-s.y, pressed)
	if held {
		s.ScrollTo(at)
	}
	s.bar = s.grip.On(s.bar)
	return held
}

// Holding reports whether a scrollbar thumb drag is active.
func (s *Scroller) Holding() bool { return s.grip.Holding() }

// Release ends an active thumb drag and reports whether one was active.
func (s *Scroller) Release() bool {
	held := s.grip.Release()
	s.bar = s.grip.On(s.bar)
	return held
}

// Hover updates scrollbar hover state for (x, y) and reports whether visual highlight changed.
func (s *Scroller) Hover(x, y int) bool {
	changed := s.grip.Hover(s.bar, y-s.y, s.OnRail(x, y))
	s.bar = s.grip.On(s.bar)
	return changed
}
