package render

import (
	"slices"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Width a view needs before it spends its last two columns on a scrollbar, a space and the bar
const ScrollbarWidth = 40

// Scrollbar beside content that scrolls: a column of one cell per row, its caps naming the paging keys, its track a timeline of turns and
// matches. Pages, lists, forms, the detail of a list, the palette and the transcript of a window all draw this one, in the last column
type Scrollbar struct {
	// Rows tall, lines of content in all, the first line in view and the lines in view
	Height, Total, Offset, Visible int
	// Lines that start a turn, ticked along the track, and lines holding a search match
	Marks, Hits []int
	// Chords that page up and down, shown on the caps
	Up, Down string
}

// What a click on a scrollbar asks for
type ScrollHit int

const (
	// Nothing, the click missing the scrollbar or nothing scrolling
	ScrollNone ScrollHit = iota
	// A page toward the start, from the top cap
	ScrollPageUp
	// A page toward the end, from the bottom cap
	ScrollPageDown
	// The place on the track under the click
	ScrollJump
)

// First row of the track and its length, between the two caps
func (s Scrollbar) track() (start, length int) {
	return 1, max(s.Height-2, 0)
}

// Reports whether the content runs past the rows in view
func (s Scrollbar) Scrolls() bool { return s.Total > s.Visible && s.Total > 0 }

// Rows the thumb covers within the track, none while nothing scrolls
func (s Scrollbar) thumb() (start, length int) {
	ts, tl := s.track()
	if tl <= 0 || !s.Scrolls() {
		return ts, 0
	}
	length = min(max(s.Visible*tl/s.Total, 1), tl)
	start = ts + s.Offset*(tl-length)/max(s.Total-s.Visible, 1)
	return start, length
}

// Reports whether row y lies on the track between the caps while the content scrolls
func (s Scrollbar) OnTrack(y int) bool {
	ts, tl := s.track()
	return s.Scrolls() && y >= ts && y < ts+tl
}

// Row of the thumb a press on row y took hold of, its middle for a press on the track beside it
func (s Scrollbar) Grab(y int) int {
	th, thl := s.thumb()
	if y >= th && y < th+thl {
		return y - th
	}
	return thl / 2
}

// Offset that puts the held row of the thumb under row y of the track
func (s Scrollbar) DragTo(y, held int) int {
	ts, tl := s.track()
	_, thl := s.thumb()
	room := tl - thl
	if room <= 0 || !s.Scrolls() {
		return s.Offset
	}
	start := min(max(y-held-ts, 0), room)
	return start * (s.Total - s.Visible) / room
}

// Track row a content line falls on, beside the line itself while nothing scrolls
func (s Scrollbar) rowOf(line int) int {
	ts, tl := s.track()
	if !s.Scrolls() {
		return min(max(line, ts), ts+tl-1)
	}
	return ts + line*tl/s.Total
}

// Cap of a paging chord, the theme symbol of its key or an arrow with the chord spelled beside it
func ScrollCap(chord, arrow string, t theme.Theme) (glyph, label string) {
	if sym, ok := t.Glyphs.Chords[chord]; ok {
		return sym, ""
	}
	return arrow, keys.Format(chord)
}

// Cells of the scrollbar from the top, one per row, blank while nothing scrolls
func (s Scrollbar) Column(t theme.Theme) []string {
	if s.Height <= 0 {
		return nil
	}
	if !s.Scrolls() {
		out := make([]string, s.Height)
		for i := range out {
			out[i] = " "
		}
		return out
	}
	gl := t.Glyphs
	out := make([]string, s.Height)
	up, _ := ScrollCap(s.Up, gl.Up, t)
	down, _ := ScrollCap(s.Down, gl.Down, t)
	out[0] = tinted(up, t.Ice, true)
	if s.Height == 1 {
		return out
	}
	out[s.Height-1] = tinted(down, t.Ice, true)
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
	// Each cell is one glyph in a color, wrapped in the sequences of its color learned once rather than styled again for every row
	for row := ts; row < ts+tl; row++ {
		onThumb := row >= th && row < th+thl
		fg, bold, glyph := t.Steel, false, gl.Track
		if onThumb {
			fg, glyph = t.Ice, gl.Heavy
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
			fg, bold, glyph = t.Accent, true, gl.Hit
		}
		out[row] = tinted(glyph, fg, bold)
	}
	return out
}

// Meaning of a click on row y of the scrollbar, and for a jump the first line to show
func (s Scrollbar) Hit(y int) (ScrollHit, int) {
	if y < 0 || y >= s.Height || !s.Scrolls() {
		return ScrollNone, 0
	}
	ts, tl := s.track()
	switch {
	case y == 0:
		return ScrollPageUp, 0
	case y == s.Height-1:
		return ScrollPageDown, 0
	case tl <= 0:
		return ScrollNone, 0
	}
	line := (y - ts) * s.Total / tl
	return ScrollJump, min(max(line-s.Visible/2, 0), max(s.Total-s.Visible, 0))
}

// Reports whether two scrollbars draw the same, their marks and hits included
func (s Scrollbar) Same(o Scrollbar) bool {
	return s.Height == o.Height && s.Total == o.Total && s.Offset == o.Offset && s.Visible == o.Visible && s.Up == o.Up && s.Down == o.Down &&
		slices.Equal(s.Marks, o.Marks) && slices.Equal(s.Hits, o.Hits)
}

// One row laid beside a scrollbar: its text, its cell of the scrollbar and the chord spelled beside a cap
type scrolledKey struct {
	text, cell, label string
}

// Rows of a body laid beside a scrollbar as last composed: the scrollbar's column drawn again only once the scrollbar changed, and each row
// composed again only once its text, its cell of the scrollbar or its label changed, so a view that only moved a spinner composes one row
// again
type Scrolled struct {
	ok   bool
	bar  Scrollbar
	w    int
	look theme.ID
	col  []string
	made map[scrolledKey]string
}

// Body rows fitted to two columns short of w with the scrollbar in the last column, a chord without a symbol set beside its cap, one row
// for each row of the scrollbar
func (b *Scrolled) Lay(bar Scrollbar, body []string, w int, t theme.Theme) []string {
	look := t.ID()
	if !b.ok || !b.bar.Same(bar) || b.look != look {
		b.col = bar.Column(t)
	}
	if !b.ok || b.w != w || b.look != look {
		b.made = nil
	}
	b.ok, b.bar, b.w, b.look = true, bar, w, look
	upLabel, downLabel := "", ""
	if bar.Scrolls() {
		_, upLabel = ScrollCap(bar.Up, "", t)
		_, downLabel = ScrollCap(bar.Down, "", t)
	}
	made := make(map[scrolledKey]string, bar.Height)
	out := make([]string, bar.Height)
	for i := range out {
		key := scrolledKey{cell: b.col[i]}
		if i < len(body) {
			key.text = body[i]
		}
		switch {
		case i == 0:
			key.label = upLabel
		case i == bar.Height-1:
			key.label = downLabel
		}
		row, ok := b.made[key]
		switch {
		case ok:
		case key.label == "" || ansi.StringWidth(key.label)+4 > w:
			row = Fit(key.text, w-2, t) + " " + key.cell
		default:
			lw := ansi.StringWidth(key.label)
			row = Fit(key.text, w-3-lw, t) + " " + Dim(key.label, t) + " " + key.cell
		}
		made[key], out[i] = row, row
	}
	b.made = made
	return out
}
