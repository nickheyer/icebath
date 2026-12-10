// Package term implements a VT/xterm terminal emulator, scrollback grid, and PTY session runner.
package term

import (
	uv "github.com/charmbracelet/ultraviolet"
)

// Shell integration marks recorded on a row via OSC 133.
const (
	MarkPrompt uint8 = 1 << iota
	MarkInput
	MarkOutput
	MarkEnd
)

// Line represents a grid row of cells, wrap state, and shell integration marks.
type Line struct {
	Cells   []uv.Cell
	Wrapped bool
	Marks   uint8
	// Exit is the command exit status when MarkEnd is set.
	Exit int
	// guard tracks cells protected from selective erase, allocated lazily.
	guard []bool
}

// setGuard marks or clears selective-erase protection on column x.
func (l *Line) setGuard(x int, on bool) {
	if l.guard == nil {
		if !on {
			return
		}
		l.guard = make([]bool, len(l.Cells))
	}
	if x >= 0 && x < len(l.guard) {
		l.guard[x] = on
	}
}

// guarded reports whether column x is protected from selective erase.
func (l *Line) guarded(x int) bool {
	return l.guard != nil && x >= 0 && x < len(l.guard) && l.guard[x]
}

// newLine allocates a blank row of w empty cells.
func newLine(w int) Line {
	cells := make([]uv.Cell, w)
	for i := range cells {
		cells[i] = uv.EmptyCell
	}
	return Line{Cells: cells}
}

// clone returns a deep copy of the row.
func (l Line) clone() Line {
	out := l
	out.Cells = append([]uv.Cell(nil), l.Cells...)
	if l.guard != nil {
		out.guard = append([]bool(nil), l.guard...)
	}
	return out
}

// blank returns an empty cell inheriting the background color of pen.
func blank(pen uv.Style) uv.Cell {
	c := uv.EmptyCell
	if pen.Bg != nil {
		c.Style.Bg = pen.Bg
	}
	return c
}

// plain reports whether cell c is an unstyled space with no hyperlink.
func plain(c *uv.Cell) bool {
	return c.Width == 1 && c.Content == " " && c.Style.IsZero() && c.Link.IsZero()
}

// used returns the column index after the last non-plain-blank cell, or 0 if empty.
func (l Line) used() int {
	n := len(l.Cells)
	for n > 0 {
		c := &l.Cells[n-1]
		if c.Width == 0 || !plain(c) {
			break
		}
		n--
	}
	return n
}

// fill fills columns [from, to] with c and clears selective-erase guards.
func (l Line) fill(from, to int, c uv.Cell) {
	from, to = max(from, 0), min(to, len(l.Cells)-1)
	for x := from; x <= to; x++ {
		uv.Line(l.Cells).Set(x, &c)
		if l.guard != nil {
			l.guard[x] = false
		}
	}
}

// set writes c at column x, clearing broken halves of any split wide character.
func (l Line) set(x int, c uv.Cell) {
	uv.Line(l.Cells).Set(x, &c)
}

// move copies n cells and their guards from from to to within the row.
func (l Line) move(to, from, n int) {
	copy(l.Cells[to:to+n], l.Cells[from:from+n])
	if l.guard != nil {
		copy(l.guard[to:to+n], l.guard[from:from+n])
	}
}
