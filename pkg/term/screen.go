package term

import (
	uv "github.com/charmbracelet/ultraviolet"
)

// charset identifies a DEC character set mapped to a G-slot.
type charset byte

const (
	charsetASCII    charset = 'B'
	charsetGraphics charset = '0'
	charsetUK       charset = 'A'
)

// cursor tracks the active print position, style, and character set state.
type cursor struct {
	x, y int
	pen  uv.Style
	link uv.Link
	// wrap is true when the last column was written and the next character must wrap first.
	wrap bool
	g    [4]charset
	gl   int
	gr   int
	// ss selects G2 or G3 for the next character only, or 0 when inactive.
	ss     int
	origin bool
}

// screen stores a cell grid, cursors, margins, and per-screen stacks.
type screen struct {
	lines []Line
	cur   cursor
	saved cursor
	kept  bool
	// Scroll region row bounds, inclusive.
	top, bot int
	// Left and right margins, inclusive, active when margin mode is enabled.
	left, right int
	tabs        []bool
	// Kitty keyboard flags stack pushed by applications (top is active).
	kitty []int
	// Pen styles pushed by XTPUSHSGR.
	pens []uv.Style
}

func newScreen(w, h int) *screen {
	s := &screen{}
	s.reset(w, h)
	return s
}

// reset initializes a blank w-by-h grid with default cursor, margins, and tabs.
func (s *screen) reset(w, h int) {
	s.lines = make([]Line, h)
	for i := range s.lines {
		s.lines[i] = newLine(w)
	}
	s.cur = cursor{g: [4]charset{charsetASCII, charsetASCII, charsetASCII, charsetASCII}, gr: 2}
	s.saved, s.kept = s.cur, false
	s.top, s.bot = 0, h-1
	s.left, s.right = 0, w-1
	s.tabs = defaultTabs(w)
	s.kitty = nil
	s.pens = nil
}

// defaultTabs returns tab stops every eight columns.
func defaultTabs(w int) []bool {
	tabs := make([]bool, max(w, 0))
	for i := 8; i < w; i += 8 {
		tabs[i] = true
	}
	return tabs
}

func (s *screen) width() int {
	if len(s.lines) == 0 {
		return 0
	}
	return len(s.lines[0].Cells)
}

// line returns row y, clamped to the last row.
func (s *screen) line(y int) *Line {
	return &s.lines[min(max(y, 0), len(s.lines)-1)]
}

// resize resizes the grid without reflowing, clipping or padding rows and clamping cursor and margins.
func (s *screen) resize(w, h int) {
	ow := s.width()
	for i := range s.lines {
		l := &s.lines[i]
		if w < ow {
			l.Cells = l.Cells[:w]
			if w > 0 && l.Cells[w-1].Width == 2 {
				l.Cells[w-1] = uv.EmptyCell
			}
		} else {
			for len(l.Cells) < w {
				l.Cells = append(l.Cells, uv.EmptyCell)
			}
		}
	}
	for len(s.lines) < h {
		s.lines = append(s.lines, newLine(w))
	}
	if len(s.lines) > h {
		over := len(s.lines) - h
		if s.cur.y >= h {
			s.lines = s.lines[over:]
			s.cur.y -= over
		} else {
			s.lines = s.lines[:h]
		}
	}
	s.fit(w, h)
}

// fit clamps cursor, saved cursor, scroll margins, and tab stops to w by h.
func (s *screen) fit(w, h int) {
	s.top, s.bot = 0, h-1
	s.left, s.right = 0, w-1
	s.cur.x, s.cur.y = min(max(s.cur.x, 0), max(w-1, 0)), min(max(s.cur.y, 0), max(h-1, 0))
	s.saved.x, s.saved.y = min(max(s.saved.x, 0), max(w-1, 0)), min(max(s.saved.y, 0), max(h-1, 0))
	s.cur.wrap = false
	tabs := make([]bool, w)
	copy(tabs, s.tabs)
	for i := len(s.tabs); i < w; i++ {
		tabs[i] = i%8 == 0
	}
	s.tabs = tabs
}

// scrollUp scrolls rows [top, bot] up by n within [left, right], filling with fill.
func (s *screen) scrollUp(top, bot, left, right, n int, fill uv.Cell) {
	if n <= 0 || top > bot {
		return
	}
	n = min(n, bot-top+1)
	full := left == 0 && right == s.width()-1
	for y := top; y <= bot; y++ {
		if y+n <= bot {
			if full {
				s.lines[y], s.lines[y+n] = s.lines[y+n], s.lines[y]
				continue
			}
			copyCells(&s.lines[y], &s.lines[y+n], left, right)
			continue
		}
		if full {
			s.lines[y] = Line{Cells: s.lines[y].Cells}
		}
		s.lines[y].fill(left, right, fill)
	}
}

// scrollDown scrolls rows [top, bot] down by n within [left, right], filling with fill.
func (s *screen) scrollDown(top, bot, left, right, n int, fill uv.Cell) {
	if n <= 0 || top > bot {
		return
	}
	n = min(n, bot-top+1)
	full := left == 0 && right == s.width()-1
	for y := bot; y >= top; y-- {
		if y-n >= top {
			if full {
				s.lines[y], s.lines[y-n] = s.lines[y-n], s.lines[y]
				continue
			}
			copyCells(&s.lines[y], &s.lines[y-n], left, right)
			continue
		}
		if full {
			s.lines[y] = Line{Cells: s.lines[y].Cells}
		}
		s.lines[y].fill(left, right, fill)
	}
}

// copyCells copies columns [left, right] and their protection flags from src to dst.
func copyCells(dst, src *Line, left, right int) {
	copy(dst.Cells[left:right+1], src.Cells[left:right+1])
	if src.guard == nil && dst.guard == nil {
		return
	}
	for x := left; x <= right; x++ {
		dst.setGuard(x, src.guarded(x))
	}
}

// nextTab returns the next tab stop after x, or the right margin.
func (s *screen) nextTab(x int) int {
	for i := x + 1; i <= s.right && i < len(s.tabs); i++ {
		if s.tabs[i] {
			return i
		}
	}
	return s.right
}

// prevTab returns the previous tab stop before x, or the left margin.
func (s *screen) prevTab(x int) int {
	for i := x - 1; i > s.left && i < len(s.tabs); i-- {
		if s.tabs[i] {
			return i
		}
	}
	return s.left
}

// clear blanks every row while preserving wraps and marks.
func (s *screen) clear(fill uv.Cell) {
	for y := range s.lines {
		s.lines[y] = Line{Cells: s.lines[y].Cells}
		s.lines[y].fill(0, s.width()-1, fill)
	}
}
