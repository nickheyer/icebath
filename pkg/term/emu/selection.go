package emu

import (
	"strings"
	"unicode"
)

// Pos identifies a cell by absolute row and column.
type Pos struct {
	Row uint64
	Col int
}

// before reports whether p precedes q in reading order.
func (p Pos) before(q Pos) bool {
	return p.Row < q.Row || (p.Row == q.Row && p.Col < q.Col)
}

// SelMode specifies how a selection expands from its anchor.
type SelMode int

const (
	SelChars SelMode = iota
	SelWords
	SelLines
	SelBlock
)

// Selection represents an inclusive cell range between Anchor and Head.
type Selection struct {
	Anchor Pos
	Head   Pos
	Mode   SelMode
}

// ordered returns the selection endpoints in reading order.
func (s *Selection) ordered() (Pos, Pos) {
	if s.Head.before(s.Anchor) {
		return s.Head, s.Anchor
	}
	return s.Anchor, s.Head
}

// span returns the inclusive column range covered on row, or false if row is outside the selection.
func (s *Selection) span(row uint64, w int, l *Line) (int, int, bool) {
	a, b := s.ordered()
	if row < a.Row || row > b.Row {
		return 0, 0, false
	}
	switch s.Mode {
	case SelBlock:
		return min(a.Col, b.Col), max(a.Col, b.Col), true
	case SelLines:
		return 0, w - 1, true
	}
	from, to := 0, w-1
	if row == a.Row {
		from = a.Col
	}
	if row == b.Row {
		to = b.Col
	}
	if l != nil && row != b.Row && l.Wrapped {
		to = w - 1
	}
	return from, to, true
}

// wordChars lists non-alphanumeric characters included in word selections.
const wordChars = "_-./~?&=%+#@:"

func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(wordChars, r)
}

// Text extracts the selected text, joining soft-wrapped lines and trimming trailing spaces.
func (e *Emulator) Text(s Selection) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, b := s.ordered()
	var sb strings.Builder
	for row := a.Row; row <= b.Row; row++ {
		l, ok := e.row(row)
		if !ok {
			break
		}
		from, to, ok := s.span(row, len(l.Cells), l)
		if !ok {
			continue
		}
		var line strings.Builder
		for x := max(from, 0); x <= to && x < len(l.Cells); x++ {
			c := &l.Cells[x]
			if c.Width == 0 {
				continue
			}
			line.WriteString(c.Content)
		}
		text := line.String()
		joined := s.Mode != SelBlock && l.Wrapped && row != b.Row
		if !joined || to < len(l.Cells)-1 {
			text = strings.TrimRight(text, " ")
		}
		sb.WriteString(text)
		if row != b.Row && !joined {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

// PlainLines atomically snapshots plain text for every retained scrollback and active screen row.
func (e *Emulator) PlainLines() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := e.back.n + len(e.scr.lines)
	out := make([]string, 0, total)
	end := e.base() + uint64(len(e.scr.lines))
	for row := e.first; row < end; row++ {
		l, ok := e.row(row)
		if !ok {
			out = append(out, "")
			continue
		}
		var line strings.Builder
		for x := range l.Cells {
			c := &l.Cells[x]
			if c.Width == 0 {
				continue
			}
			line.WriteString(c.Content)
		}
		out = append(out, strings.TrimRight(line.String(), " "))
	}
	return out
}

// WordAt returns the start and end positions of the word at p, or (p, p) on whitespace.
func (e *Emulator) WordAt(p Pos) (Pos, Pos) {
	e.mu.Lock()
	defer e.mu.Unlock()
	kind := func(q Pos) int {
		l, ok := e.row(q.Row)
		if !ok || q.Col < 0 || q.Col >= len(l.Cells) {
			return -1
		}
		c := &l.Cells[q.Col]
		if c.Width == 0 && q.Col > 0 {
			c = &l.Cells[q.Col-1]
		}
		rs := []rune(c.Content)
		switch {
		case len(rs) == 0 || rs[0] == ' ':
			return 0
		case wordRune(rs[0]):
			return 1
		}
		return 2
	}
	want := kind(p)
	if want <= 0 {
		return p, p
	}
	from, to := p, p
	for {
		q, ok := e.step(from, -1)
		if !ok || kind(q) != want {
			break
		}
		from = q
	}
	for {
		q, ok := e.step(to, 1)
		if !ok || kind(q) != want {
			break
		}
		to = q
	}
	if l, ok := e.row(to.Row); ok && to.Col+1 < len(l.Cells) && l.Cells[to.Col+1].Width == 0 {
		to.Col++
	}
	return from, to
}

// step moves p by d (-1 or +1) along the logical line, returning false at line boundaries.
func (e *Emulator) step(p Pos, d int) (Pos, bool) {
	l, ok := e.row(p.Row)
	if !ok {
		return p, false
	}
	w := len(l.Cells)
	if d < 0 {
		if p.Col > 0 {
			return Pos{p.Row, p.Col - 1}, true
		}
		if p.Row == e.first {
			return p, false
		}
		prev, ok := e.row(p.Row - 1)
		if !ok || !prev.Wrapped {
			return p, false
		}
		return Pos{p.Row - 1, len(prev.Cells) - 1}, true
	}
	if p.Col < w-1 {
		return Pos{p.Row, p.Col + 1}, true
	}
	if !l.Wrapped {
		return p, false
	}
	if _, ok := e.row(p.Row + 1); !ok {
		return p, false
	}
	return Pos{p.Row + 1, 0}, true
}

// LineAt returns the first and last positions of the logical line containing p, including soft wraps.
func (e *Emulator) LineAt(p Pos) (Pos, Pos) {
	e.mu.Lock()
	defer e.mu.Unlock()
	from, to := Pos{p.Row, 0}, Pos{p.Row, e.w - 1}
	for from.Row > e.first {
		prev, ok := e.row(from.Row - 1)
		if !ok || !prev.Wrapped {
			break
		}
		from.Row--
	}
	for {
		l, ok := e.row(to.Row)
		if !ok || !l.Wrapped {
			break
		}
		if _, ok := e.row(to.Row + 1); !ok {
			break
		}
		to.Row++
	}
	if l, ok := e.row(to.Row); ok {
		to.Col = len(l.Cells) - 1
	}
	return from, to
}

// Prompt returns the absolute row of the nearest prompt mark above (d < 0) or below (d >= 0) from, or false if none.
func (e *Emulator) Prompt(from uint64, d int) (uint64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := e.base() + uint64(len(e.scr.lines))
	if total == 0 || total <= e.first {
		return 0, false
	}
	last := total - 1
	row := from
	if d < 0 {
		if row <= e.first {
			return 0, false
		}
		if row > last+1 {
			row = last + 1
		}
		for row > e.first {
			row--
			if l, ok := e.row(row); ok && l.Marks&MarkPrompt != 0 {
				return row, true
			}
		}
		return 0, false
	}
	if row >= last {
		return 0, false
	}
	if row < e.first {
		row = e.first
		if l, ok := e.row(row); ok && l.Marks&MarkPrompt != 0 {
			return row, true
		}
	}
	for row < last {
		row++
		if l, ok := e.row(row); ok && l.Marks&MarkPrompt != 0 {
			return row, true
		}
	}
	return 0, false
}
