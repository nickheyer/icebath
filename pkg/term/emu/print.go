package emu

import (
	"sync"
	"unicode"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// widthOf measures grapheme widths consistently with the host renderer.
var widthOf = uv.WidthMethod(ansi.GraphemeWidth)

// graphics maps DEC Special Graphics characters selected by ESC ( 0, built on first use.
var graphics = sync.OnceValue(func() map[rune]rune {
	return map[rune]rune{
		'`': '◆', 'a': '▒', 'b': '␉', 'c': '␌', 'd': '␍', 'e': '␊', 'f': '°', 'g': '±', 'h': '␤', 'i': '␋',
		'j': '┘', 'k': '┐', 'l': '┌', 'm': '└', 'n': '┼', 'o': '⎺', 'p': '⎻', 'q': '─', 'r': '⎼', 's': '⎽',
		't': '├', 'u': '┤', 'v': '┴', 'w': '┬', 'x': '│', 'y': '≤', 'z': '≥', '{': 'π', '|': '≠', '}': '£', '~': '·',
	}
})

// translate maps r through the active G-slot character set.
func (e *Emulator) translate(r rune) rune {
	c := &e.scr.cur
	set := c.g[c.gl]
	if c.ss != 0 {
		set = c.g[c.ss]
		c.ss = 0
	} else if r >= 0xa0 && r <= 0xff && c.gr >= 0 {
		set = c.g[c.gr]
	}
	switch set {
	case charsetGraphics:
		if m, ok := graphics()[r]; ok {
			return m
		}
	case charsetUK:
		if r == '#' {
			return '£'
		}
	}
	return r
}

// joins reports whether r extends the preceding grapheme instead of starting a new cell.
func joins(r rune) bool {
	switch {
	case r == 0x200d, r == 0xfe0f, r == 0xfe0e:
		return true
	case r >= 0x1f3fb && r <= 0x1f3ff:
		return true
	case unicode.Is(unicode.Mn, r), unicode.Is(unicode.Me, r), unicode.Is(unicode.Mc, r):
		return true
	case r >= 0xe0020 && r <= 0xe007f:
		return true
	}
	return false
}

func regional(r rune) bool { return r >= 0x1f1e6 && r <= 0x1f1ff }

// print writes a printable rune at the cursor, handling wrapping, insertion, and grapheme joining.
func (e *Emulator) print(r rune) {
	r = e.translate(r)
	s := e.scr
	c := &s.cur
	if joins(r) || e.joiner || (regional(r) && e.lastRegional()) {
		if e.join(r) {
			e.joiner = r == 0x200d
			return
		}
	}
	e.joiner = r == 0x200d
	if e.joiner {
		return
	}
	w := widthOf.StringWidth(string(r))
	if w <= 0 {
		return
	}
	w = min(w, 2)
	if c.wrap && e.modes.autowrap {
		e.wrapLine()
	}
	cell := uv.Cell{Content: string(r), Width: w, Style: c.pen, Link: c.link}
	if w == 2 && s.right-s.left < 1 {
		w = 1
		cell = uv.Cell{Content: " ", Width: 1, Style: c.pen, Link: c.link}
	} else if w == 2 && c.x+1 > s.right {
		if e.modes.autowrap {
			s.line(c.y).set(c.x, blank(c.pen))
			e.wrapLine()
		} else {
			c.x = max(s.right-1, s.left)
		}
	}
	if e.modes.insert {
		e.insertCells(w)
	}
	l := s.line(c.y)
	l.set(c.x, cell)
	if e.protect || l.guard != nil {
		for i := 0; i < w; i++ {
			l.setGuard(c.x+i, e.protect)
		}
	}
	e.advance(w)
}

// advance moves the cursor right by w columns, setting pending wrap at the right margin.
func (e *Emulator) advance(w int) {
	s := e.scr
	c := &s.cur
	if c.x+w > s.right {
		c.x = s.right
		c.wrap = e.modes.autowrap
		return
	}
	c.x += w
	c.wrap = false
}

// wrapLine marks the current row as soft-wrapped and advances to the next line.
func (e *Emulator) wrapLine() {
	s := e.scr
	s.line(s.cur.y).Wrapped = true
	s.cur.x = s.left
	s.cur.wrap = false
	e.index()
}

// lastRegional reports whether the previous cell contains a single unpaired regional indicator.
func (e *Emulator) lastRegional() bool {
	cell := e.lastCell()
	if cell == nil {
		return false
	}
	rs := []rune(cell.Content)
	return len(rs) == 1 && regional(rs[0])
}

// lastCell returns the most recently printed cell, or nil at the start of a fresh row.
func (e *Emulator) lastCell() *uv.Cell {
	s := e.scr
	c := s.cur
	x := c.x
	if !c.wrap {
		x--
	}
	for x >= 0 {
		cell := &s.line(c.y).Cells[x]
		if cell.Width > 0 {
			return cell
		}
		x--
	}
	if c.y > 0 && s.line(c.y-1).Wrapped {
		prev := s.line(c.y - 1)
		for x := len(prev.Cells) - 1; x >= 0; x-- {
			if prev.Cells[x].Width > 0 {
				return &prev.Cells[x]
			}
		}
	}
	return nil
}

// join appends r to the last cell's grapheme cluster, widening it if needed.
func (e *Emulator) join(r rune) bool {
	cell := e.lastCell()
	if cell == nil {
		return false
	}
	content := cell.Content + string(r)
	w := min(max(widthOf.StringWidth(content), 1), 2)
	cell.Content = content
	if w == cell.Width {
		return true
	}
	s := e.scr
	c := &s.cur
	l := s.line(c.y)
	x := -1
	for i := range l.Cells {
		if &l.Cells[i] == cell {
			x = i
		}
	}
	if x < 0 {
		return true
	}
	if w == 2 && x+1 <= s.right {
		if l.Cells[x+1].Width == 2 {
			l.set(x+1, blank(c.pen))
		}
		l.Cells[x+1] = uv.Cell{}
		cell.Width = 2
		if !c.wrap {
			e.advance(1)
		}
	}
	return true
}

// insertCells shifts cells right by n from the cursor within margins, dropping overflow.
func (e *Emulator) insertCells(n int) {
	s := e.scr
	c := s.cur
	if c.x < s.left || c.x > s.right {
		return
	}
	l := s.line(c.y)
	n = min(n, s.right-c.x+1)
	if s.right+1 <= len(l.Cells)-1 && l.Cells[s.right+1].Width == 0 && l.Cells[s.right].Width == 2 {
		l.set(s.right, blank(c.pen))
	}
	l.move(c.x+n, c.x, s.right+1-n-c.x)
	l.fill(c.x, c.x+n-1, blank(c.pen))
	e.splitWide(l, c.x+n)
	e.splitWide(l, s.right+1)
}

// splitWide clears orphaned halves of a wide character split at column x.
func (e *Emulator) splitWide(l *Line, x int) {
	if x <= 0 || x >= len(l.Cells) {
		return
	}
	if l.Cells[x].Width == 0 && l.Cells[x-1].Width != 2 {
		l.Cells[x] = uv.EmptyCell
	}
	if l.Cells[x-1].Width == 2 && l.Cells[x].Width != 0 {
		l.Cells[x-1] = uv.EmptyCell
	}
}

// deleteCells deletes n cells at the cursor within margins, filling from the right margin.
func (e *Emulator) deleteCells(n int) {
	s := e.scr
	c := s.cur
	if c.x < s.left || c.x > s.right {
		return
	}
	l := s.line(c.y)
	n = min(n, s.right-c.x+1)
	if l.Cells[c.x].Width == 0 {
		l.set(c.x, blank(c.pen))
	}
	l.move(c.x, c.x+n, s.right+1-n-c.x)
	l.fill(s.right-n+1, s.right, blank(c.pen))
	e.splitWide(l, c.x)
	e.splitWide(l, s.right+1)
}

// eraseCells blanks n cells starting at the cursor.
func (e *Emulator) eraseCells(n int) {
	s := e.scr
	c := s.cur
	s.line(c.y).fill(c.x, min(c.x+n-1, e.w-1), blank(c.pen))
}

// index moves the cursor down one row, scrolling the region if at the bottom margin.
func (e *Emulator) index() {
	s := e.scr
	c := &s.cur
	switch {
	case c.y == s.bot:
		e.scrollRegionUp(1)
	case c.y < e.h-1:
		c.y++
	}
	c.wrap = false
}

// reverseIndex moves the cursor up one row, scrolling the region down if at the top margin.
func (e *Emulator) reverseIndex() {
	s := e.scr
	c := &s.cur
	switch {
	case c.y == s.top:
		e.scrollRegionDown(1)
	case c.y > 0:
		c.y--
	}
	c.wrap = false
}

// scrollRegionUp scrolls the region up n rows, pushing full-width top-screen rows to scrollback.
func (e *Emulator) scrollRegionUp(n int) {
	s := e.scr
	left, right := e.hMargins()
	if s.top == 0 && left == 0 && right == e.w-1 && s == e.main {
		// Push evicted rows to scrollback and reuse returned cell slices before scrolling clears them.
		for i := 0; i < min(n, s.bot-s.top+1); i++ {
			l := &s.lines[s.top+i]
			*l = Line{Cells: e.scrollOut(*l)}
		}
	}
	s.scrollUp(s.top, s.bot, left, right, n, blank(s.cur.pen))
}

// scrollRegionDown scrolls the region down n rows.
func (e *Emulator) scrollRegionDown(n int) {
	s := e.scr
	left, right := e.hMargins()
	s.scrollDown(s.top, s.bot, left, right, n, blank(s.cur.pen))
}

// hMargins returns the active horizontal margins (full width unless margin mode is set).
func (e *Emulator) hMargins() (int, int) {
	if e.modes.margins {
		return e.scr.left, e.scr.right
	}
	return 0, e.w - 1
}

// carriageReturn moves the cursor to the left margin (or column 0 if already before the margin).
func (e *Emulator) carriageReturn() {
	s := e.scr
	c := &s.cur
	if c.x >= s.left || !e.modes.margins {
		c.x = s.left
	} else {
		c.x = 0
	}
	c.wrap = false
}

// lineFeed performs a line feed and optional carriage return in newline mode.
func (e *Emulator) lineFeed() {
	e.index()
	if e.modes.newline {
		e.carriageReturn()
	}
}

// backspace moves the cursor left one column, wrapping back to the prior row in reverse-wrap mode.
func (e *Emulator) backspace() {
	s := e.scr
	c := &s.cur
	if c.wrap {
		c.wrap = false
		return
	}
	left := s.left
	if c.x < left {
		left = 0
	}
	if c.x > left {
		c.x--
		return
	}
	if e.modes.reverseWrap && e.modes.autowrap && c.y > s.top {
		c.y--
		c.x = s.right
	}
}

// tab advances the cursor to the next tab stop.
func (e *Emulator) tab() {
	s := e.scr
	c := &s.cur
	c.x = s.nextTab(c.x)
	c.wrap = false
}

// moveTo moves the cursor to 0-based (x, y), clamped to active margins and origin mode.
func (e *Emulator) moveTo(x, y int) {
	s := e.scr
	c := &s.cur
	top, bot := 0, e.h-1
	left, right := 0, e.w-1
	if c.origin {
		top, bot = s.top, s.bot
		if e.modes.margins {
			left, right = s.left, s.right
		}
		x += left
		y += top
	}
	c.x = min(max(x, left), right)
	c.y = min(max(y, top), bot)
	c.wrap = false
}

// moveBy moves the cursor by (dx, dy), clamped within active margins.
func (e *Emulator) moveBy(dx, dy int) {
	s := e.scr
	c := &s.cur
	top, bot := 0, e.h-1
	if c.y >= s.top && c.y <= s.bot {
		top, bot = s.top, s.bot
	}
	left, right := 0, e.w-1
	if e.modes.margins && c.x >= s.left && c.x <= s.right {
		left, right = s.left, s.right
	}
	c.x = min(max(c.x+dx, left), right)
	c.y = min(max(c.y+dy, top), bot)
	c.wrap = false
}

// eraseDisplay blanks the screen below (0), above (1), entirely (2), or clears scrollback (3).
func (e *Emulator) eraseDisplay(mode int, selective bool) {
	s := e.scr
	c := s.cur
	fill := blank(c.pen)
	w := e.w
	switch mode {
	case 0:
		e.eraseRow(c.y, c.x, w-1, fill, selective)
		for y := c.y + 1; y < e.h; y++ {
			e.eraseRow(y, 0, w-1, fill, selective)
		}
	case 1:
		for y := 0; y < c.y; y++ {
			e.eraseRow(y, 0, w-1, fill, selective)
		}
		e.eraseRow(c.y, 0, c.x, fill, selective)
	case 2:
		for y := 0; y < e.h; y++ {
			e.eraseRow(y, 0, w-1, fill, selective)
		}
	case 3:
		e.first += uint64(e.back.n)
		e.back.clear()
	}
	s.cur.wrap = false
}

// eraseLine blanks the row to the right of the cursor (0), to the left (1), or entirely (2).
func (e *Emulator) eraseLine(mode int, selective bool) {
	s := e.scr
	c := s.cur
	fill := blank(c.pen)
	switch mode {
	case 0:
		e.eraseRow(c.y, c.x, e.w-1, fill, selective)
	case 1:
		e.eraseRow(c.y, 0, c.x, fill, selective)
	case 2:
		e.eraseRow(c.y, 0, e.w-1, fill, selective)
	}
	s.cur.wrap = false
}

// eraseRow blanks columns [from, to], skipping protected cells when selective is true.
func (e *Emulator) eraseRow(y, from, to int, fill uv.Cell, selective bool) {
	l := e.scr.line(y)
	if !selective {
		l.fill(from, to, fill)
		if from == 0 && to >= e.w-1 {
			l.Wrapped = false
		}
		return
	}
	for x := max(from, 0); x <= to && x < len(l.Cells); x++ {
		if !l.guarded(x) {
			l.set(x, fill)
		}
	}
}

// insertLines inserts n blank rows at the cursor inside the scroll region.
func (e *Emulator) insertLines(n int) {
	s := e.scr
	c := s.cur
	if c.y < s.top || c.y > s.bot {
		return
	}
	left, right := e.hMargins()
	if e.modes.margins && (c.x < s.left || c.x > s.right) {
		return
	}
	s.scrollDown(c.y, s.bot, left, right, n, blank(c.pen))
	s.cur.x = left
	s.cur.wrap = false
}

// deleteLines deletes n rows at the cursor inside the scroll region.
func (e *Emulator) deleteLines(n int) {
	s := e.scr
	c := s.cur
	if c.y < s.top || c.y > s.bot {
		return
	}
	left, right := e.hMargins()
	if e.modes.margins && (c.x < s.left || c.x > s.right) {
		return
	}
	s.scrollUp(c.y, s.bot, left, right, n, blank(c.pen))
	s.cur.x = left
	s.cur.wrap = false
}

// insertColumns inserts n blank columns across the scroll region.
func (e *Emulator) insertColumns(n int) {
	s := e.scr
	c := s.cur
	left, right := e.hMargins()
	if c.x < left || c.x > right || c.y < s.top || c.y > s.bot {
		return
	}
	n = min(n, right-c.x+1)
	for y := s.top; y <= s.bot; y++ {
		l := s.line(y)
		l.move(c.x+n, c.x, right+1-n-c.x)
		l.fill(c.x, c.x+n-1, blank(c.pen))
		e.splitWide(l, c.x+n)
		e.splitWide(l, right+1)
	}
}

// deleteColumns deletes n columns across the scroll region.
func (e *Emulator) deleteColumns(n int) {
	s := e.scr
	c := s.cur
	left, right := e.hMargins()
	if c.x < left || c.x > right || c.y < s.top || c.y > s.bot {
		return
	}
	n = min(n, right-c.x+1)
	for y := s.top; y <= s.bot; y++ {
		l := s.line(y)
		l.move(c.x, c.x+n, right+1-n-c.x)
		l.fill(right-n+1, right, blank(c.pen))
		e.splitWide(l, c.x)
		e.splitWide(l, right+1)
	}
}

// alignmentTest fills the screen with 'E' (DECALN).
func (e *Emulator) alignmentTest() {
	s := e.scr
	cell := uv.Cell{Content: "E", Width: 1}
	for y := range s.lines {
		s.lines[y] = Line{Cells: s.lines[y].Cells}
		s.lines[y].fill(0, e.w-1, cell)
	}
	s.top, s.bot = 0, e.h-1
	s.left, s.right = 0, e.w-1
	s.cur.x, s.cur.y, s.cur.wrap = 0, 0, false
}

// saveCursor saves the cursor position, pen, character sets, and origin mode.
func (e *Emulator) saveCursor() {
	e.scr.saved = e.scr.cur
	e.scr.kept = true
}

// restoreCursor restores the saved cursor, or moves home if none was saved.
func (e *Emulator) restoreCursor() {
	s := e.scr
	if !s.kept {
		s.cur = cursor{g: s.cur.g, gl: s.cur.gl, gr: s.cur.gr}
		e.moveTo(0, 0)
		return
	}
	saved := s.saved
	s.cur = saved
	s.cur.x = min(max(saved.x, 0), e.w-1)
	s.cur.y = min(max(saved.y, 0), e.h-1)
	s.cur.wrap = false
	s.cur.ss = 0
}

// switchScreen switches between the main and alternate screens, optionally clearing and saving the cursor.
func (e *Emulator) switchScreen(alt, clear, save bool) {
	if alt == e.modes.alt {
		if alt && clear {
			e.alt.clear(blank(e.scr.cur.pen))
		}
		return
	}
	if alt {
		if save {
			e.saveCursor()
		}
		e.alt.cur = e.main.cur
		e.alt.top, e.alt.bot = 0, e.h-1
		e.alt.left, e.alt.right = 0, e.w-1
		e.scr = e.alt
		if clear {
			e.alt.clear(blank(e.scr.cur.pen))
		}
	} else {
		if clear {
			e.alt.clear(blank(e.scr.cur.pen))
		}
		e.main.cur = e.alt.cur
		e.scr = e.main
		if save {
			e.restoreCursor()
		}
	}
	e.modes.alt = alt
	e.joiner = false
}
