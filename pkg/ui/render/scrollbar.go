package render

import (
	"image/color"
	"slices"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// ScrollbarWidth is the width that a view needs before it gives the scrollbar's rail its last space.Rail columns.
const ScrollbarWidth = 12

// BarWidth is the number of columns that the scrollbar itself takes, in the last column inside a pane's rail. The rail's other columns
// are always blank, so a highlighted row's background never reaches the bar.
const BarWidth = 1

// Scrollbar is the scrollbar beside scrolling content: a column with one cell per row, caps that show the paging keys, and a track that
// marks turns and matches, with a thumb as long as the content's visible share. Every scrolling pane draws it in its rail's last column,
// and a Grip keeps its pointer state.
//
// The bar shows only while the content runs past the visible rows. Three rows or more show both caps and a track between them, two rows
// show only the caps, and one row shows the one cap that pages toward the content left to see: down until the end, then up.
type Scrollbar struct {
	// Height in rows, the total content lines, the first visible line and the visible line count
	Height, Total, Offset, Visible int
	// Lines that start a turn, ticked along the track, and lines holding a search match
	Marks, Hits []int
	// Chords that page up and down, shown on the caps
	Up, Down string
	// Point is one past the bar row under the pointer, and zero while the pointer is off the bar. Held reports whether the thumb is held
	// through a drag. Together they light the part of the bar that the pointer is on.
	Point int
	Held  bool
}

// ScrollHit is the request that a click on a scrollbar makes.
type ScrollHit int

const (
	// ScrollNone is a click that misses the scrollbar, or a click while nothing scrolls.
	ScrollNone ScrollHit = iota
	// ScrollPageUp is a page toward the start, from the top cap.
	ScrollPageUp
	// ScrollPageDown is a page toward the end, from the bottom cap.
	ScrollPageDown
	// ScrollJump is a press on the track, which grabs the thumb: on the thumb it keeps the offset, and beside it the thumb's middle jumps
	// to the pressed place.
	ScrollJump
)

// ScrollPart is a part of a scrollbar, which lights while the pointer is on it.
type ScrollPart int

const (
	// PartNone means that the pointer is off the bar, or that nothing scrolls.
	PartNone ScrollPart = iota
	// PartUp is the top cap, which pages toward the start.
	PartUp
	// PartDown is the bottom cap, which pages toward the end.
	PartDown
	// PartTrack is the track beside the thumb.
	PartTrack
	// PartThumb is the thumb.
	PartThumb
)

// track returns the track's first row and its length, between the two caps. A bar under three rows has no track.
func (s Scrollbar) track() (start, length int) {
	return 1, max(s.Height-2, 0)
}

// Scrolls reports whether the content runs past the visible rows.
func (s Scrollbar) Scrolls() bool { return s.Total > s.Visible && s.Total > 0 }

// last returns the largest offset, which shows the content's last line on the last visible row.
func (s Scrollbar) last() int { return max(s.Total-s.Visible, 0) }

// thumbLen returns the thumb's length on a track tl rows long: the visible share of the content, rounded, never under one row, and short
// of the full track whenever the track has two rows or more, so a content one line longer than the rows still moves the thumb.
func (s Scrollbar) thumbLen(tl int) int {
	if tl <= 1 {
		return tl
	}
	return min(max((2*s.Visible*tl+s.Total)/(2*s.Total), 1), tl-1)
}

// thumbAt returns the thumb's first track row, counted from the track's first row, for offset o on a track with room rows to spare beside the
// thumb. The thumb touches the top of the track at offset zero and the bottom at the last offset, and on a track with room for it, it
// touches neither end at any offset between them, so the bar always shows whether there is more to see.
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

// thumb returns the bar rows that the thumb covers, zero rows while nothing scrolls or the bar has no track.
func (s Scrollbar) thumb() (start, length int) {
	ts, tl := s.track()
	if tl <= 0 || !s.Scrolls() {
		return ts, 0
	}
	length = s.thumbLen(tl)
	return ts + s.thumbAt(s.Offset, tl-length), length
}

// lone reports whether the bar is one row tall, which shows a single cap: the bottom cap until the content's end, then the top cap.
func (s Scrollbar) lone() bool { return s.Height == 1 }

// Part returns the part of the bar on row y, PartNone off the bar or while nothing scrolls.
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

// Lit returns the part of the bar that lights: the thumb while it is held, otherwise the part under the pointer.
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

// OnTrack reports whether row y lies on the track between the caps while the content scrolls, where a press grabs the thumb.
func (s Scrollbar) OnTrack(y int) bool {
	ts, tl := s.track()
	return s.Scrolls() && y >= ts && y < ts+tl
}

// Grab returns the thumb row that a press on row y grabbed, or the thumb's middle for a press on the track beside it, where the thumb then
// jumps.
func (s Scrollbar) Grab(y int) int {
	th, thl := s.thumb()
	if y >= th && y < th+thl {
		return y - th
	}
	return thl / 2
}

// DragTo returns the offset that puts the thumb's held row under bar row y. The pointer may be anywhere, above or under the bar included:
// the thumb stops at its track's ends. An offset that keeps the thumb in place stays unchanged, so grabbing the thumb never moves the
// content, and the thumb at either end of its track shows the content's start or its end exactly. Between the ends, it returns the offset
// that puts the thumb nearest the pointer.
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
	// The thumb's row only grows with the offset, so halving finds the first offset that puts the thumb on the row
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

// rowOf returns a content line's track row, and the row beside the line itself while nothing scrolls.
func (s Scrollbar) rowOf(line int) int {
	ts, tl := s.track()
	if !s.Scrolls() {
		return min(max(line, ts), ts+tl-1)
	}
	return ts + line*tl/s.Total
}

// capOf returns the glyph a scrollbar's cap shows for a paging chord: the theme's symbol for the chord's key, otherwise the arrow.
func capOf(chord, arrow string, t theme.Theme) string {
	if sym, ok := t.Glyphs.Chords[chord]; ok {
		return sym
	}
	return arrow
}

// Column returns the scrollbar's cells from the top, one per row, blank while nothing scrolls. It draws from the theme's colors and glyphs,
// so the bar reads the same way in the ASCII glyph set and the plain style.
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
	// A cap under the pointer is drawn in reverse, like a pressed key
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
	// The pointer anywhere on the bar brightens the track. The track under the pointer takes its own ground, and the thumb under the
	// pointer or held is drawn in reverse. The thumb then lights apart from the track in every style, including the plain style
	trackFg := t.Steel
	if lit != PartNone {
		trackFg = t.SteelBright
	}
	var trackBg color.Color
	if lit == PartTrack {
		trackBg = t.Ghost
	}
	thumbLit := lit == PartThumb
	// Each cell is one glyph in a color, wrapped in its color's sequences, learned once instead of styled again for every row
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

// Hit returns the meaning of a press on scrollbar row y, and for a press on the track the offset it moves to: the offset unchanged on the
// thumb, and beside the thumb the offset that puts the thumb's middle on the row pressed.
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

// Same reports whether two scrollbars draw the same, including their marks, their hits and their lit part.
func (s Scrollbar) Same(o Scrollbar) bool {
	return s.Height == o.Height && s.Total == o.Total && s.Offset == o.Offset && s.Visible == o.Visible && s.Up == o.Up && s.Down == o.Down &&
		s.Lit() == o.Lit() && slices.Equal(s.Marks, o.Marks) && slices.Equal(s.Hits, o.Hits)
}

// Grip is a scrollbar's pointer state, which every scrolling pane keeps beside its bar: the bar row under the pointer, which lights the part
// there, and the thumb row held through a drag. A pane dresses its bar with the grip (On) whenever it builds the bar.
type Grip struct {
	// point is one past the bar row under the pointer, and zero while the pointer is off the bar. held is one past the thumb row held
	// through a drag, and zero between drags.
	point, held int
}

// On returns the bar with the grip's pointer and hold on it, so the bar lights the part the pointer is on.
func (g Grip) On(s Scrollbar) Scrollbar {
	s.Point, s.Held = g.point, g.held > 0
	return s
}

// Holding reports whether the thumb is held through a drag.
func (g Grip) Holding() bool { return g.held > 0 }

// Press takes a left press on bar row y. A cap returns its page request, which the pane carries out with its own paging. A press on the
// track grabs the thumb and returns ScrollJump with the offset to show: the same offset on the thumb, and beside it the offset that puts
// the thumb's middle under the pointer. The drag then follows the pointer until the button comes up (Drag).
func (g *Grip) Press(s Scrollbar, y int) (ScrollHit, int) {
	hit, at := s.Hit(y)
	if hit == ScrollJump {
		g.held = s.Grab(y) + 1
	}
	return hit, at
}

// Drag follows the pointer at bar row y while the thumb is held, wherever the pointer is, and returns the offset that keeps the held thumb
// row under the pointer. pressed is false when the pointer moved with no button down: the release was missed, so the thumb is released.
// It reports false while the thumb is not held.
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

// Release releases the thumb and reports whether it was held.
func (g *Grip) Release() bool {
	held := g.held > 0
	g.held = 0
	return held
}

// Hover puts the pointer on bar row y while on is true, and off the bar otherwise, and reports whether the bar's lit part changed, which
// is the only case in which the pane draws again.
func (g *Grip) Hover(s Scrollbar, y int, on bool) bool {
	before := g.On(s).Lit()
	g.point = 0
	if on && y >= 0 && y < s.Height {
		g.point = y + 1
	}
	return g.On(s).Lit() != before
}

// Drop forgets the pointer and releases the thumb, for a bar that is no longer drawn, and reports whether either was set.
func (g *Grip) Drop() bool {
	had := g.point > 0 || g.held > 0
	g.point, g.held = 0, 0
	return had
}

// scrolledKey is one row laid beside a scrollbar: its text and its scrollbar cell.
type scrolledKey struct {
	text, cell string
}

// Scrolled keeps a body's rows laid beside a scrollbar at the last paint. The scrollbar's column is drawn again only when the scrollbar
// changed, and each row is composed again only when its text or its scrollbar cell changed, so a view that only moved a spinner composes
// one row again.
type Scrolled struct {
	ok   bool
	bar  Scrollbar
	w    int
	look theme.ID
	col  []string
	made map[scrolledKey]string
}

// Lay returns the body's rows beside the scrollbar in a pane w columns wide, one row for each scrollbar row: each row fitted to the pane's
// width less the bar, then the scrollbar's cell in the pane's last column. A row, a highlighted row's background included, ends before the
// rail, so the rail's blank columns stay blank and set every row and every highlight apart from the bar.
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
