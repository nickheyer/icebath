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

// Ordered marks a card whose content keeps left-to-right cell order even in RTL layouts (its frame still mirrors).
type Ordered interface {
	KeepsOrder() bool
}

// Mirror enables or disables right-to-left frame mirroring when using an RTL language.
func (m *Model) Mirror(on bool) {
	if m.mirror != on {
		m.mirror = on
		m.Repaint()
	}
}

// mirrored reports whether RTL mirroring is active.
func (m *Model) mirrored() bool { return m.mirror && lang.RightToLeft() }

// keepOrder records e's content rect if e implements Ordered and KeepsOrder returns true.
func (m *Model) keepOrder(e *entry, x, y, w, h int) {
	if ordered, ok := e.card.(Ordered); ok && ordered.KeepsOrder() && w > 0 && h > 0 {
		m.keepers = append(m.keepers, Box{x, y, w, h})
	}
}

// rtlRows caches the previous RTL frame pass: input/output lines, column mappings, ordered boxes, and scratch marks.
type rtlRows struct {
	in, out []uv.Line
	from    [][]int
	boxes   []Box
	blocks  []bool
}

// stretch represents a contiguous cell span [start, end) laid out as an atomic unit.
type stretch struct {
	start, end int
	kept       bool
}

// layRightToLeft reorders buffer rows for RTL display while preserving Ordered regions and unchanged cached rows.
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

// blankFills allows transparent/blank cells between block glyphs in a sprite row.
func blankFills(*uv.Cell) bool { return true }

// rowRightToLeft reorders a single row for RTL display while keeping Ordered regions and image/sprite spans intact.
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

// keeperAt returns the Ordered box covering (x, y), if any.
func (m *Model) keeperAt(x, y int) (Box, bool) {
	for _, b := range m.keepers {
		if x >= b.X && x < b.X+b.W && y >= b.Y && y < b.Y+b.H {
			return b, true
		}
	}
	return Box{}, false
}

// partRightToLeft applies bidi reordering and character mirroring to cells [start, end), keeping multi-cell graphemes together.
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

// composedColumn maps displayed column x on row y back to its pre-RTL composed column.
func (m *Model) composedColumn(x, y int) int {
	t := &m.rtl
	if !m.mirrored() || y < 0 || y >= len(t.from) || x < 0 || x >= len(t.from[y]) {
		return x
	}
	return t.from[y][x]
}

// screenColumn maps pre-RTL composed column x on row y to its displayed column.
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

// composedMouse translates a mouse event's X coordinate from displayed RTL columns to composed coordinates.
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
