package render

import (
	"image/color"
	"slices"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// ScrollbarWidth is the minimum view width required before reserving space.Rail columns for a scrollbar.
const ScrollbarWidth = 12

// BarWidth is the width in columns of the scrollbar itself (1 cell), placed at the rightmost column
// so preceding rail columns stay blank and prevent row highlights from touching the bar.
const BarWidth = 1

// Scrollbar renders a vertical scrollbar track with paging caps, turn/search markers, and a proportional thumb.
// It is visible only when Total > Visible: 3+ rows show both caps and track, 2 rows show both caps,
// and 1 row shows a single directional cap.
type Scrollbar struct {
	// Height, Total, Offset, and Visible define the viewport geometry in rows and lines.
	Height, Total, Offset, Visible int
	// Marks and Hits list line indices highlighted along the track for turns and search matches.
	Marks, Hits []int
	// Up and Down name the keybindings shown as paging cap glyphs.
	Up, Down string
	// Point is the 1-based hovered bar row (0 when unhovered), and Held indicates an active thumb drag.
	Point int
	Held  bool
}

// ScrollHit identifies the action triggered by clicking a scrollbar row.
type ScrollHit int

const (
	// ScrollNone indicates a click outside the scrollbar or when content does not scroll.
	ScrollNone ScrollHit = iota
	// ScrollPageUp requests paging toward the start from the top cap.
	ScrollPageUp
	// ScrollPageDown requests paging toward the end from the bottom cap.
	ScrollPageDown
	// ScrollJump indicates a track or thumb press that grabs the thumb and jumps to the pressed position if outside the thumb.
	ScrollJump
)

// ScrollPart identifies the hovered or active region of a scrollbar.
type ScrollPart int

const (
	// PartNone indicates the pointer is outside the scrollbar or content does not scroll.
	PartNone ScrollPart = iota
	// PartUp is the top paging cap.
	PartUp
	// PartDown is the bottom paging cap.
	PartDown
	// PartTrack is the track area outside the thumb.
	PartTrack
	// PartThumb is the draggable thumb.
	PartThumb
)

// track returns the starting row index and length of the track between the caps.
func (s Scrollbar) track() (start, length int) {
	return 1, max(s.Height-2, 0)
}

// Scrolls reports whether content exceeds the visible viewport.
func (s Scrollbar) Scrolls() bool { return s.Total > s.Visible && s.Total > 0 }

// last returns the maximum scroll offset.
func (s Scrollbar) last() int { return max(s.Total-s.Visible, 0) }

// thumbLen computes the rounded thumb height on a track of length tl, leaving at least 1 row of travel when tl >= 2.
func (s Scrollbar) thumbLen(tl int) int {
	if tl <= 1 {
		return tl
	}
	return min(max((2*s.Visible*tl+s.Total)/(2*s.Total), 1), tl-1)
}

// thumbAt computes the thumb's starting offset within the track for scroll offset o and slack room,
// keeping interior positions strictly between the ends when room >= 2.
func (s Scrollbar) thumbAt(o, room int) int {
	last := s.last()
	switch {
	case room <= 0 || o <= 0:
		return 0
	case o >= last:
		return room
	}
	at := (2*o*room + last) / (2 * last)
	if room >= 2 {
		at = min(max(at, 1), room-1)
	}
	return at
}

// thumb returns the bar row range covered by the thumb.
func (s Scrollbar) thumb() (start, length int) {
	ts, tl := s.track()
	if tl <= 0 || !s.Scrolls() {
		return ts, 0
	}
	length = s.thumbLen(tl)
	return ts + s.thumbAt(s.Offset, tl-length), length
}

// lone reports whether the scrollbar is 1 row tall and shows a single cap.
func (s Scrollbar) lone() bool { return s.Height == 1 }

// Part returns the scrollbar part at row y, or PartNone if out of bounds or not scrollable.
func (s Scrollbar) Part(y int) ScrollPart {
	if y < 0 || y >= s.Height || !s.Scrolls() {
		return PartNone
	}
	switch {
	case s.lone() && s.Offset >= s.last():
		return PartUp
	case s.lone():
		return PartDown
	case y == 0:
		return PartUp
	case y == s.Height-1:
		return PartDown
	}
	if th, thl := s.thumb(); y >= th && y < th+thl {
		return PartThumb
	}
	return PartTrack
}

// Lit returns the highlighted part: PartThumb while dragging, or the part under Point.
func (s Scrollbar) Lit() ScrollPart {
	switch {
	case !s.Scrolls():
		return PartNone
	case s.Held:
		return PartThumb
	case s.Point > 0:
		return s.Part(s.Point - 1)
	}
	return PartNone
}

// OnTrack reports whether row y is within the clickable track region between the caps.
func (s Scrollbar) OnTrack(y int) bool {
	ts, tl := s.track()
	return s.Scrolls() && y >= ts && y < ts+tl
}

// Grab returns the thumb-relative row grabbed at y, or the thumb midpoint when clicking the track.
func (s Scrollbar) Grab(y int) int {
	th, thl := s.thumb()
	if y >= th && y < th+thl {
		return y - th
	}
	return thl / 2
}

// DragTo computes the scroll offset that places the grabbed thumb row at bar row y,
// clamping at the top and bottom of the track and keeping Offset unchanged if the thumb does not move.
func (s Scrollbar) DragTo(y, held int) int {
	ts, tl := s.track()
	thl := s.thumbLen(tl)
	room := tl - thl
	if room <= 0 || !s.Scrolls() {
		return s.Offset
	}
	at := min(max(y-held-ts, 0), room)
	last := s.last()
	switch {
	case at == s.thumbAt(s.Offset, room):
		return s.Offset
	case at == 0:
		return 0
	case at == room:
		return last
	}
	// Binary search for the first offset where thumbAt reaches at.
	lo, hi := 0, last
	for lo < hi {
		mid := (lo + hi) / 2
		if s.thumbAt(mid, room) >= at {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo > 0 && at-s.thumbAt(lo-1, room) < s.thumbAt(lo, room)-at {
		return lo - 1
	}
	return lo
}

// rowOf maps a content line index to its corresponding track row.
func (s Scrollbar) rowOf(line int) int {
	ts, tl := s.track()
	if !s.Scrolls() {
		return min(max(line, ts), ts+tl-1)
	}
	return ts + line*tl/s.Total
}

// capOf returns the glyph for a paging cap keybinding, falling back to arrow.
func capOf(chord, arrow string, t theme.Theme) string {
	if sym, ok := t.Glyphs.Chords[chord]; ok {
		return sym
	}
	return arrow
}

// Column renders the scrollbar cells top-to-bottom for theme t, or blank spaces when not scrollable.
func (s Scrollbar) Column(t theme.Theme) []string {
	if s.Height <= 0 {
		return nil
	}
	out := make([]string, s.Height)
	if !s.Scrolls() {
		for i := range out {
			out[i] = " "
		}
		return out
	}
	gl := t.Glyphs
	lit := s.Lit()
	// Draw hovered caps in reverse video.
	capCell := func(glyph string, part ScrollPart) string {
		if lit == part {
			return tintedOn(glyph, t.Bg, t.Ice, true)
		}
		return tinted(glyph, t.Ice, true)
	}
	up := capOf(s.Up, gl.Up, t)
	down := capOf(s.Down, gl.Down, t)
	if s.lone() {
		if s.Part(0) == PartUp {
			out[0] = capCell(up, PartUp)
		} else {
			out[0] = capCell(down, PartDown)
		}
		return out
	}
	out[0] = capCell(up, PartUp)
	out[s.Height-1] = capCell(down, PartDown)
	ts, tl := s.track()
	th, thl := s.thumb()
	kinds := make([]int, s.Height)
	if tl > 0 && s.Total > 0 {
		for _, l := range s.Marks {
			if row := s.rowOf(l); row >= ts && row < ts+tl {
				kinds[row] = max(kinds[row], 1)
			}
		}
		for _, l := range s.Hits {
			if row := s.rowOf(l); row >= ts && row < ts+tl {
				kinds[row] = 2
			}
		}
	}
	// Brighten the track on hover, tint hovered track background, and invert the thumb when hovered or dragged.
	trackFg := t.Steel
	if lit != PartNone {
		trackFg = t.SteelBright
	}
	var trackBg color.Color
	if lit == PartTrack {
		trackBg = t.Ghost
	}
	thumbLit := lit == PartThumb
	// Render each track cell using cached ANSI style sequences.
	for row := ts; row < ts+tl; row++ {
		onThumb := row >= th && row < th+thl
		fg, bg, bold, glyph := trackFg, trackBg, false, gl.Track
		if onThumb {
			fg, bg, glyph = t.Ice, nil, gl.Heavy
			if thumbLit {
				fg, bg = t.Bg, t.Ice
			}
		}
		switch kinds[row] {
		case 1:
			glyph = gl.Tick
			if onThumb {
				glyph = gl.HeavyTick
			} else {
				fg = t.SteelBright
			}
		case 2:
			bold, glyph = true, gl.Hit
			if !onThumb || !thumbLit {
				fg = t.Accent
			}
		}
		out[row] = tintedOn(glyph, fg, bg, bold)
	}
	return out
}

// Hit returns the ScrollHit action and target offset for a click at row y.
func (s Scrollbar) Hit(y int) (ScrollHit, int) {
	switch s.Part(y) {
	case PartUp:
		return ScrollPageUp, 0
	case PartDown:
		return ScrollPageDown, 0
	case PartTrack, PartThumb:
		return ScrollJump, s.DragTo(y, s.Grab(y))
	}
	return ScrollNone, 0
}

// Same reports whether two scrollbars produce identical rendered output.
func (s Scrollbar) Same(o Scrollbar) bool {
	return s.Height == o.Height && s.Total == o.Total && s.Offset == o.Offset && s.Visible == o.Visible && s.Up == o.Up && s.Down == o.Down &&
		s.Lit() == o.Lit() && slices.Equal(s.Marks, o.Marks) && slices.Equal(s.Hits, o.Hits)
}

// Grip tracks pointer hover and drag state for a scrollbar across frames.
type Grip struct {
	// point is the 1-based hovered row (0 when off), and held is the 1-based grabbed thumb row (0 when idle).
	point, held int
}

// On applies the grip's hover and drag state to s.
func (g Grip) On(s Scrollbar) Scrollbar {
	s.Point, s.Held = g.point, g.held > 0
	return s
}

// Holding reports whether the thumb is currently being dragged.
func (g Grip) Holding() bool { return g.held > 0 }

// Press handles a left mouse press at row y, starting a thumb drag on track/thumb hits.
func (g *Grip) Press(s Scrollbar, y int) (ScrollHit, int) {
	hit, at := s.Hit(y)
	if hit == ScrollJump {
		g.held = s.Grab(y) + 1
	}
	return hit, at
}

// Drag returns the updated scroll offset for pointer row y while dragging, releasing the thumb if pressed is false.
func (g *Grip) Drag(s Scrollbar, y int, pressed bool) (int, bool) {
	if g.held == 0 {
		return s.Offset, false
	}
	if !pressed {
		g.held = 0
		return s.Offset, false
	}
	return g.On(s).DragTo(y, g.held-1), true
}

// Release ends any active thumb drag and reports whether a drag was active.
func (g *Grip) Release() bool {
	held := g.held > 0
	g.held = 0
	return held
}

// Hover updates the hovered row y when on is true and reports whether the highlighted part changed.
func (g *Grip) Hover(s Scrollbar, y int, on bool) bool {
	before := g.On(s).Lit()
	g.point = 0
	if on && y >= 0 && y < s.Height {
		g.point = y + 1
	}
	return g.On(s).Lit() != before
}

// Drop clears hover and drag state and reports whether either was active.
func (g *Grip) Drop() bool {
	had := g.point > 0 || g.held > 0
	g.point, g.held = 0, 0
	return had
}

// scrolledKey caches a composed body line paired with its scrollbar cell.
type scrolledKey struct {
	text, cell string
}

// Scrolled caches composed body-and-scrollbar rows so unchanged scrollbar columns and unchanged lines are not recomposed.
type Scrolled struct {
	ok   bool
	bar  Scrollbar
	w    int
	look theme.ID
	col  []string
	made map[scrolledKey]string
}

// Lay combines body lines with the rendered scrollbar column in a pane w columns wide,
// padding each line to w - BarWidth so row backgrounds do not touch the bar.
func (b *Scrolled) Lay(bar Scrollbar, body []string, w int, t theme.Theme) []string {
	look := t.ID()
	if !b.ok || !b.bar.Same(bar) || b.look != look {
		b.col = bar.Column(t)
	}
	if !b.ok || b.w != w || b.look != look {
		b.made = nil
	}
	b.ok, b.bar, b.w, b.look = true, bar, w, look
	made := make(map[scrolledKey]string, bar.Height)
	out := make([]string, bar.Height)
	for i := range out {
		key := scrolledKey{cell: b.col[i]}
		if i < len(body) {
			key.text = body[i]
		}
		row, ok := b.made[key]
		if !ok {
			row = Fit(key.text, w-BarWidth) + key.cell
		}
		made[key], out[i] = row, row
	}
	b.made = made
	return out
}
