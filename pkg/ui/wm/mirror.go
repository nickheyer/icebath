package wm

import (
	"slices"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Ordered is a card with content that keeps its drawing order when the window is drawn right to left, such as a terminal with a program
// that lays out its own screen. The card moves to the mirrored place, and its content stays unchanged.
type Ordered interface {
	KeepsOrder() bool
}

// Mirror sets whether the frame is drawn right to left while the window language is written right to left. False keeps the frame left to
// right in every language, for a terminal that does its own mirroring.
func (m *Model) Mirror(on bool) {
	if m.mirror != on {
		m.mirror = on
		m.Repaint()
	}
}

// Whether the frame is drawn right to left now
func (m *Model) mirrored() bool { return m.mirror && lang.RightToLeft() }

// Notes the content of the card as a region that keeps its order, when the card says it does
func (m *Model) keepOrder(e *entry, x, y, w, h int) {
	if ordered, ok := e.card.(Ordered); ok && ordered.KeepsOrder() && w > 0 && h > 0 {
		m.keepers = append(m.keepers, Box{x, y, w, h})
	}
}

// rtlRows keeps the frame rows last laid out right to left: each row's composed cells and shown cells, the composed column for each shown
// cell, the regions that kept their order in that frame, and a scratch row marking the cells in block glyph pictures.
type rtlRows struct {
	in, out []uv.Line
	from    [][]int
	boxes   []Box
	blocks  []bool
}

// stretch is a cell range in a row that is laid out as one piece: a character with the cells its width takes, or a run of cells that
// keeps its order.
type stretch struct {
	start, end int
	kept       bool
}

// layRightToLeft lays out every frame row the way a right to left interface shows it. The bidirectional algorithm lays out the parts
// between regions that keep their order from the right edge, and those regions move unchanged to their mirrored places. When the regions
// match the previous frame, a row that did not change reuses its last layout.
func (m *Model) layRightToLeft(buf screen) {
	t := &m.rtl
	if len(t.in) != len(buf.Lines) {
		t.in, t.out, t.from = make([]uv.Line, len(buf.Lines)), make([]uv.Line, len(buf.Lines)), make([][]int, len(buf.Lines))
	}
	same := slices.Equal(m.keepers, t.boxes)
	t.boxes = append(t.boxes[:0], m.keepers...)
	for y, line := range buf.Lines {
		if same && t.out[y] != nil && slices.Equal(line, t.in[y]) {
			copy(line, t.out[y])
			continue
		}
		t.in[y] = append(t.in[y][:0], line...)
		out, from := m.rowRightToLeft(line, y)
		t.out[y], t.from[y] = out, from
		copy(line, out)
	}
}

// blankFills reports that any blank cell may lie between the block glyphs in a picture row, such as a sprite's clear cells.
func blankFills(*uv.Cell) bool { return true }

// rowRightToLeft returns the row the way a right to left interface shows it, and the composed column for each shown cell. A run of picture
// cells keeps its order: kitty cells and the cells a picture is placed over identify the image columns they show, and the block glyphs
// in a text picture would show it mirrored, each half block on the wrong side. A picture row in block glyphs is kept in one piece, with
// the blank cells between its glyphs, so the parts of a sprite never trade places.
func (m *Model) rowRightToLeft(line uv.Line, y int) (uv.Line, []int) {
	blocks := pictured(line, blankFills, &m.rtl.blocks)
	picture := func(x int) bool { return gfx.Pictured(&line[x]) || x < len(blocks) && blocks[x] }
	var parts []stretch
	for x := 0; x < len(line); {
		if b, ok := m.keeperAt(x, y); ok {
			end := min(b.X+b.W, len(line))
			parts = append(parts, stretch{start: x, end: end, kept: true})
			x = end
			continue
		}
		if picture(x) {
			start := x
			for x < len(line) && picture(x) {
				x++
			}
			parts = append(parts, stretch{start: start, end: x, kept: true})
			continue
		}
		start := x
		for x < len(line) {
			if _, ok := m.keeperAt(x, y); ok || picture(x) {
				break
			}
			x++
		}
		parts = append(parts, stretch{start: start, end: x})
	}
	out, from := make(uv.Line, 0, len(line)), make([]int, 0, len(line))
	for i := len(parts) - 1; i >= 0; i-- {
		part := parts[i]
		if part.kept {
			out = append(out, line[part.start:part.end]...)
			for x := part.start; x < part.end; x++ {
				from = append(from, x)
			}
			continue
		}
		out, from = partRightToLeft(line, part.start, part.end, out, from)
	}
	return out, from
}

// keeperAt returns the region that keeps its order at the cell, and false when no such region covers the cell.
func (m *Model) keeperAt(x, y int) (Box, bool) {
	for _, b := range m.keepers {
		if x >= b.X && x < b.X+b.W && y >= b.Y && y < b.Y+b.H {
			return b, true
		}
	}
	return Box{}, false
}

// partRightToLeft appends the cells from start to end to out in the order that a right to left paragraph shows them, and appends the
// composed column for each cell to from. A wide character keeps the cell that its width takes after it, and a character that points a
// way, such as a bracket, is mirrored where the text reads right to left.
func partRightToLeft(line uv.Line, start, end int, out uv.Line, from []int) (uv.Line, []int) {
	var cells []stretch
	var runes []rune
	for x := start; x < end; {
		next := x + 1
		for next < end && line[next].Width == 0 && line[x].Width > 1 {
			next++
		}
		r, _ := utf8.DecodeRuneInString(line[x].Content)
		if line[x].Content == "" {
			r = ' '
		}
		cells, runes = append(cells, stretch{start: x, end: next}), append(runes, r)
		x = next
	}
	order, backward := base.Visual(runes)
	for i, at := range order {
		cell := cells[at]
		first := line[cell.start]
		if backward[i] && utf8.RuneCountInString(first.Content) == 1 {
			if r, _ := utf8.DecodeRuneInString(first.Content); base.Mirror(r) != r {
				first.Content = string(base.Mirror(r))
			}
		}
		out, from = append(out, first), append(from, cell.start)
		for x := cell.start + 1; x < cell.end; x++ {
			out, from = append(out, line[x]), append(from, x)
		}
	}
	return out, from
}

// composedColumn returns the composed frame column for a column shown on the row, or the column unchanged while the frame is not drawn
// right to left.
func (m *Model) composedColumn(x, y int) int {
	t := &m.rtl
	if !m.mirrored() || y < 0 || y >= len(t.from) || x < 0 || x >= len(t.from[y]) {
		return x
	}
	return t.from[y][x]
}

// screenColumn returns the shown column on the row for a cell composed at column x.
func (m *Model) screenColumn(x, y int) int {
	t := &m.rtl
	if !m.mirrored() || y < 0 || y >= len(t.from) {
		return x
	}
	if at := slices.Index(t.from[y], x); at >= 0 {
		return at
	}
	return x
}

// composedMouse returns the mouse event in composed frame columns: its column becomes the column where the shown cell was composed.
func (m *Model) composedMouse(msg tea.MouseMsg) tea.MouseMsg {
	if !m.mirrored() {
		return msg
	}
	mo := msg.Mouse()
	mo.X = m.composedColumn(mo.X, mo.Y)
	if moved, ok := relocate(msg, mo).(tea.MouseMsg); ok {
		return moved
	}
	return msg
}
