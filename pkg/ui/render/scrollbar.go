package render

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// ScrollbarWidth is the width that a view needs before it gives its last two columns to a scrollbar: a blank and the bar.
const ScrollbarWidth = 40

// Scrollbar is the scrollbar beside scrolling content: a column with one cell per row, caps that show the paging keys, and a track that is a
// timeline of turns and matches. Pages, lists, forms, list details, the palette and window transcripts all draw it in their last column.
type Scrollbar struct {
	// Height in rows, the total content lines, the first visible line and the visible line count
	Height, Total, Offset, Visible int
	// Lines that start a turn, ticked along the track, and lines holding a search match
	Marks, Hits []int
	// Chords that page up and down, shown on the caps
	Up, Down string
}

// ScrollHit is the request that a click on a scrollbar makes.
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

// track returns the track's first row and its length, between the two caps.
func (s Scrollbar) track() (start, length int) {
	return 1, max(s.Height-2, 0)
}

// Scrolls reports whether the content runs past the visible rows.
func (s Scrollbar) Scrolls() bool { return s.Total > s.Visible && s.Total > 0 }

// thumb returns the track rows that the thumb covers, zero rows while nothing scrolls.
func (s Scrollbar) thumb() (start, length int) {
	ts, tl := s.track()
	if tl <= 0 || !s.Scrolls() {
		return ts, 0
	}
	length = min(max(s.Visible*tl/s.Total, 1), tl)
	start = ts + s.Offset*(tl-length)/max(s.Total-s.Visible, 1)
	return start, length
}

// OnTrack reports whether row y lies on the track between the caps while the content scrolls.
func (s Scrollbar) OnTrack(y int) bool {
	ts, tl := s.track()
	return s.Scrolls() && y >= ts && y < ts+tl
}

// Grab returns the thumb row that a press on row y grabbed, or the thumb's middle for a press on the track beside it.
func (s Scrollbar) Grab(y int) int {
	th, thl := s.thumb()
	if y >= th && y < th+thl {
		return y - th
	}
	return thl / 2
}

// DragTo returns the offset that puts the thumb's held row under track row y.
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

// capOf returns the glyph a scrollbar's cap shows for a paging chord: the theme's symbol for the chord's key, otherwise the arrow.
func capOf(chord, arrow string, t theme.Theme) string {
	if sym, ok := t.Glyphs.Chords[chord]; ok {
		return sym
	}
	return arrow
}

// Column returns the scrollbar's cells from the top, one per row, blank while nothing scrolls.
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
	up := capOf(s.Up, gl.Up, t)
	down := capOf(s.Down, gl.Down, t)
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
	// Each cell is one glyph in a color, wrapped in its color's sequences, learned once instead of styled again for every row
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

// Hit returns the meaning of a click on scrollbar row y, and for a jump the first line to show.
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

// Same reports whether two scrollbars draw the same, including their marks and hits.
func (s Scrollbar) Same(o Scrollbar) bool {
	return s.Height == o.Height && s.Total == o.Total && s.Offset == o.Offset && s.Visible == o.Visible && s.Up == o.Up && s.Down == o.Down &&
		slices.Equal(s.Marks, o.Marks) && slices.Equal(s.Hits, o.Hits)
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
// width less the rail, then the rail's blank column, then the scrollbar's cell in the pane's last column.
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
	blank := strings.Repeat(" ", space.Rail-1)
	for i := range out {
		key := scrolledKey{cell: b.col[i]}
		if i < len(body) {
			key.text = body[i]
		}
		row, ok := b.made[key]
		if !ok {
			row = Fit(key.text, w-space.Rail, t) + blank + key.cell
		}
		made[key], out[i] = row, row
	}
	b.made = made
	return out
}
