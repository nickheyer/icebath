package tty

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Cell is one grid column. The first column in a cluster has the cluster text and width, and every other column in the cluster has width
// zero.
type Cell struct {
	Text  string
	Width uint8
	Style Style
	Link  uint32
	Rider string
	After string
}

// blankCell is a column that the toolkit leaves untouched: a space in the default style.
var blankCell = Cell{Text: " ", Width: 1}

// Column covered by the cluster to its left
var coveredCell = Cell{}

// Single byte strings for ASCII, so the parser never allocates for plain text
var asciiText = func() (t [128]string) {
	for i := range t {
		t[i] = string(rune(i))
	}
	return t
}()

// Reports whether the column continues a wide cluster
func (c *Cell) covered() bool { return c.Width == 0 }

// Cell reduced to what shows, a plain blank keeping only its background and link
func (c Cell) shown() Cell {
	if c.Text == " " && c.Rider == "" && c.After == "" && c.Style.Under == UnderNone && c.Style.Attrs&(AttrReverse|AttrStrike) == 0 {
		c.Style = Style{Bg: c.Style.Bg}
	}
	if c.Width == 0 {
		return coveredCell
	}
	return c
}

// Reports whether two columns hold the same cluster in the same style, link and riders
func sameCell(a, b *Cell) bool {
	if a.Width == 0 || b.Width == 0 {
		return a.Width == b.Width
	}
	return *a == *b
}

// Frame is the grid of cells that a view requests, in rows of W columns.
type Frame struct {
	W, H  int
	Cells []Cell
}

// Row returns the cells in row y.
func (f *Frame) Row(y int) []Cell { return f.Cells[y*f.W : (y+1)*f.W] }

// reset resizes the frame to w columns and h rows, fills it with blank cells and reuses the cell storage.
func (f *Frame) reset(w, h int) {
	f.W, f.H = w, h
	if cap(f.Cells) < w*h {
		f.Cells = make([]Cell, w*h)
	}
	f.Cells = f.Cells[:w*h]
	for i := range f.Cells {
		f.Cells[i] = blankCell
	}
}

// putCell places a cell at column x in a row and clears the clusters that it overlaps.
func putCell(row []Cell, x int, c Cell) {
	w := int(c.Width)
	for i := x; i < x+w && i < len(row); i++ {
		if row[i].covered() {
			for j := i - 1; j >= 0; j-- {
				covered := row[j].covered()
				row[j] = blankCell
				if !covered {
					break
				}
			}
		}
	}
	for i := x + w; i < len(row) && row[i].covered(); i++ {
		row[i] = blankCell
	}
	row[x] = c
	for i := 1; i < w; i++ {
		row[x+i] = coveredCell
	}
}

// parser parses view content into the frame with grapheme widths, the same width method that the window manager uses when it composes. It
// keeps the source text for each row, so when only some rows in a view change, only those rows are parsed again.
type parser struct {
	p       *ansi.Parser
	links   *linkTable
	profile colorprofile.Profile
	colors  map[Color]Color
	// For each frame row: the source text, whether the row may be kept while that text stays the same, the column where its last written
	// cell sits or -1, and whether the last parse changed the row
	lines   []string
	kept    []bool
	last    []int
	changed []bool
}

// Parser sharing the renderer's link table
func newParser(links *linkTable) *parser {
	return &parser{p: ansi.NewParser(), links: links, profile: colorprofile.TrueColor, colors: map[Color]Color{}}
}

// forget marks every row unkept, so the next parse reads every row again, for example after the color profile changes.
func (ps *parser) forget() { clear(ps.kept) }

// parse fills the frame from content and leaves out lines past the height and clusters past the width. A row keeps its cells when its text
// matches the text from the last parse and the row begins and ends with no open style, link or sequence. Every other row is parsed again
// and marked changed.
func (ps *parser) parse(f *Frame, content string, w, h int) {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if f.W != w || f.H != h || len(ps.lines) != h {
		f.reset(w, h)
		ps.lines, ps.kept, ps.last, ps.changed = make([]string, h), make([]bool, h), make([]int, h), make([]bool, h)
		for y := range ps.changed {
			ps.changed[y] = true
		}
	}
	if h == 0 || w == 0 {
		return
	}
	if !ps.rows(f, content, w, h) {
		ps.whole(f, content, w, h)
	}
}

// rows parses the content row by row and keeps each row with unchanged text. It returns false when a sequence runs on past the end of a
// line, because only a parse over the full content reads that sequence the way the terminal does.
func (ps *parser) rows(f *Frame, content string, w, h int) bool {
	var (
		pen          Style
		link         uint32
		lastX, lastY = -1, -1
		rider        string
	)
	rest, more := content, content != ""
	for y := 0; y < h; y++ {
		line := ""
		if more {
			if at := strings.IndexByte(rest, '\n'); at >= 0 {
				line, rest = rest[:at], rest[at+1:]
			} else {
				line, rest, more = rest, "", false
			}
		}
		clean := pen == (Style{}) && link == 0 && rider == ""
		if clean && ps.kept[y] && ps.lines[y] == line {
			if ps.last[y] >= 0 {
				lastX, lastY = ps.last[y], y
			}
			continue
		}
		row := f.Row(y)
		for x := range row {
			row[x] = blankCell
		}
		ps.lines[y] = strings.Clone(line)
		ps.changed[y] = true
		var state byte
		lastX, lastY, pen, link, rider, state = ps.line(row, ps.lines[y], y, w, lastX, lastY, pen, link, rider)
		if state != 0 {
			return false
		}
		ps.kept[y] = clean && pen == (Style{}) && link == 0 && rider == ""
		ps.last[y] = -1
		if lastY == y {
			ps.last[y] = lastX
		}
	}
	if rider != "" && lastY >= 0 && lastY < h {
		c := &f.Row(lastY)[lastX]
		c.After += rider
		ps.kept[lastY], ps.changed[lastY] = false, true
	}
	return true
}

// line parses one line into its row from the pen, link and riding sequences the previous line left, returning them in their state at
// the line's end, with the last cell written and the sequence parser's state at its end. The line is read without what unhide removes.
func (ps *parser) line(row []Cell, str string, y, w, lastX, lastY int, pen Style, link uint32, rider string) (int, int, Style, uint32, string, byte) {
	var state byte
	x := 0
	str = unhide(str)
	for len(str) > 0 {
		seq, width, n, next := ansi.DecodeSequence(str, state, ps.p)
		if n == 1 && seq[0] > 0x1f && seq[0] < 0x7f && len(str) > 1 && str[1] >= 0xc0 {
			if cluster, cw := ansi.FirstGraphemeCluster(str, ansi.GraphemeWidth); len(cluster) > 1 {
				seq, width, n = cluster, cw, len(cluster)
			}
		}
		switch {
		case width > 0:
			if x+width <= w {
				text := seq
				if len(seq) == 1 && seq[0] < 0x80 {
					text = asciiText[seq[0]]
				}
				putCell(row, x, Cell{Text: text, Width: uint8(width), Style: ps.style(text, pen), Link: link, Rider: rider})
				lastX, lastY = x, y
			}
			rider = ""
			x += width
		case ansi.HasCsiPrefix(seq) && ps.p.Command() == 'm':
			readSGR(ps.p.Params(), &pen)
		case ansi.HasOscPrefix(seq) && ps.p.Command() == 8:
			link = ps.readLink(ps.p.Data())
		case len(seq) > 0 && seq[0] >= 0xc0:
			if lastY == y && lastX >= 0 {
				row[lastX].Text += seq
			}
		case rideable(seq):
			rider += seq
		}
		state = next
		str = str[n:]
	}
	return lastX, lastY, pen, link, rider, state
}

// style returns the style for a cell with the text in the terminal's profile. A kitty cell keeps its colors in any profile that writes
// colors, because they identify its image.
func (ps *parser) style(text string, pen Style) Style {
	if imageCell(text) && ps.profile != colorprofile.NoTTY {
		return pen
	}
	return convertStyle(pen, ps.profile, ps.colors)
}

// styleOfUV returns a composed cell's style with every attribute but conceal, which no cell carries, because only stored text can ask
// for it and it hides the text it is set on. The attribute bits of the two packages are the same.
func styleOfUV(s uv.Style) Style {
	return Style{
		Fg:    ColorOf(s.Fg),
		Bg:    ColorOf(s.Bg),
		Ul:    ColorOf(s.UnderlineColor),
		Under: uint8(s.Underline),
		Attrs: uint8(s.Attrs) &^ AttrConceal,
	}
}

func (ps *parser) ensureSize(f *Frame, w, h int) {
	if f.W != w || f.H != h || len(ps.changed) != h {
		f.reset(w, h)
		ps.lines, ps.kept, ps.last, ps.changed = make([]string, h), make([]bool, h), make([]int, h), make([]bool, h)
		for y := range ps.changed {
			ps.changed[y] = true
		}
	}
}

// fillRow fills a frame row from a row of composed cells. It is the last gate of the direct path: a cell made by any means reaches the
// frame with the text cellText gives it and with no conceal.
func (ps *parser) fillRow(row []Cell, src uv.Line, w int) {
	for x := range row {
		row[x] = blankCell
	}
	for x := 0; x < len(src) && x < w; {
		uc := src[x]
		if uc.Width <= 0 {
			x++
			continue
		}
		text, rider, after := ps.cellText(uc.Content)
		var link uint32
		if uc.Link.URL != "" {
			link = ps.links.id(uc.Link.URL, uc.Link.Params)
		}
		cw := uc.Width
		if x+cw <= w {
			putCell(row, x, Cell{Text: text, Width: uint8(cw), Style: ps.style(text, styleOfUV(uc.Style)), Link: link, Rider: rider, After: after})
		}
		x += cw
	}
}

// cellText returns the text of a composed cell the way the parser reads the same text in a view: its clusters with the marks joined to
// them, and the sequences that ride with a cell before and after that text, all without what unhide removes. Every other control and
// sequence is dropped, so no cell moves the cursor, changes the terminal's state or carries a sequence that a view could not carry, and
// every byte that is not UTF-8 becomes U+FFFD, so the bytes of two cells side by side never join into a character neither holds. A
// cell left with no text is a blank. A cell that needs no change keeps its own text and costs no allocation.
func (ps *parser) cellText(content string) (text, rider, after string) {
	switch {
	case content == "":
		return " ", "", ""
	case len(content) == 1 && content[0] >= 0x20 && content[0] < 0x7f:
		return asciiText[content[0]], "", ""
	case len(content) == 1:
		return " ", "", ""
	}
	text = content
	if strings.ContainsFunc(content, func(r rune) bool { return r < 0x20 || r == 0x7f || r == utf8.RuneError }) {
		text = ""
		var state byte
		for str := unhide(strings.ToValidUTF8(content, string(utf8.RuneError))); len(str) > 0; {
			seq, width, n, next := ansi.DecodeSequence(str, state, ps.p)
			switch {
			case width > 0 || len(seq) > 0 && seq[0] >= 0xc0:
				text += seq
			case rideable(seq) && text == "":
				rider += seq
			case rideable(seq):
				after += seq
			}
			state = next
			str = str[n:]
		}
	}
	if text = unhide(text); text == "" {
		text = " "
	}
	return text, rider, after
}

// fill updates f directly from composed uv.Line rows, skipping unchanged rows and bypassing ANSI encoding/decoding.
func (ps *parser) fill(f *Frame, lines []uv.Line, prev *[]uv.Line, w, h int) {
	ps.ensureSize(f, w, h)
	if len(*prev) != h {
		next := make([]uv.Line, h)
		copy(next, *prev)
		*prev = next
	}
	if h == 0 || w == 0 {
		return
	}
	for y := 0; y < h; y++ {
		var src uv.Line
		if y < len(lines) {
			src = lines[y]
		}
		if ps.kept[y] && slices.Equal(src, (*prev)[y]) {
			continue
		}
		(*prev)[y] = append((*prev)[y][:0], src...)
		ps.fillRow(f.Row(y), src, w)
		ps.kept[y] = true
		ps.changed[y] = true
	}
}

// refill rebuilds unkept rows from the stored direct uv.Line snapshot without aliasing prev (for resize/profile changes).
func (ps *parser) refill(f *Frame, prev []uv.Line, w, h int) {
	ps.ensureSize(f, w, h)
	if h == 0 || w == 0 {
		return
	}
	for y := 0; y < h; y++ {
		if ps.kept[y] {
			continue
		}
		var src uv.Line
		if y < len(prev) {
			src = prev[y]
		}
		ps.fillRow(f.Row(y), src, w)
		ps.kept[y] = true
		ps.changed[y] = true
	}
}

// whole parses the full content in one pass the way the terminal reads it, for content with a sequence running across lines. Every row is
// marked changed and none is kept. The content is read without what unhide removes.
func (ps *parser) whole(f *Frame, content string, w, h int) {
	f.reset(w, h)
	for y := range ps.kept {
		ps.kept[y], ps.changed[y], ps.lines[y] = false, true, ""
	}
	if content == "" {
		return
	}
	var (
		state        byte
		pen          Style
		link         uint32
		x, y         int
		lastX, lastY = -1, -1
		rider        string
	)
	row := f.Row(0)
	str := unhide(content)
	for len(str) > 0 && y < h {
		seq, width, n, next := ansi.DecodeSequence(str, state, ps.p)
		if n == 1 && seq[0] > 0x1f && seq[0] < 0x7f && len(str) > 1 && str[1] >= 0xc0 {
			if cluster, cw := ansi.FirstGraphemeCluster(str, ansi.GraphemeWidth); len(cluster) > 1 {
				seq, width, n = cluster, cw, len(cluster)
			}
		}
		switch {
		case width > 0:
			if x+width <= w {
				text := seq
				if len(seq) == 1 && seq[0] < 0x80 {
					text = asciiText[seq[0]]
				}
				putCell(row, x, Cell{Text: text, Width: uint8(width), Style: ps.style(text, pen), Link: link, Rider: rider})
				lastX, lastY = x, y
			}
			rider = ""
			x += width
		case seq == "\n":
			y++
			x = 0
			if y < h {
				row = f.Row(y)
			}
		case ansi.HasCsiPrefix(seq) && ps.p.Command() == 'm':
			readSGR(ps.p.Params(), &pen)
		case ansi.HasOscPrefix(seq) && ps.p.Command() == 8:
			link = ps.readLink(ps.p.Data())
		case len(seq) > 0 && seq[0] >= 0xc0:
			if lastY == y && lastX >= 0 {
				row[lastX].Text += seq
			}
		case rideable(seq):
			rider += seq
		}
		state = next
		str = str[n:]
	}
	if rider != "" && lastY >= 0 && lastY < h {
		c := &f.Row(lastY)[lastX]
		c.After += rider
	}
}

// readLink returns the link ID for an OSC 8 body, or zero when the body closes a link or has another form.
func (ps *parser) readLink(data []byte) uint32 {
	parts := strings.SplitN(string(data), ";", 3)
	if len(parts) != 3 {
		return 0
	}
	return ps.links.id(parts[2], parts[1])
}

// rideable reports whether a sequence travels with the next cell: a terminated string sequence that does not change any cell or lasting
// state
func rideable(seq string) bool {
	if !ansi.HasApcPrefix(seq) && !ansi.HasDcsPrefix(seq) && !ansi.HasSosPrefix(seq) && !ansi.HasPmPrefix(seq) {
		return false
	}
	n := len(seq)
	if n < 2 || seq[n-1] != '\\' || seq[n-2] != ansi.ESC {
		return false
	}
	e := effectOf([]byte(seq))
	return !e.edits && !e.sticky
}

// unhide returns text without what would make a terminal show it other than it reads: a carriage return that no line feed follows, which
// takes the write position back to the start of the row so the text after it covers the text before it, a C1 control, which a terminal
// can obey as the start of a sequence, and the bidirectional controls and TAG characters that term.StripToolMetadata removes, which
// reorder text or hide it. A carriage return before a line feed stays, and so do an emoji tag sequence such as a flag, zero width joiners
// and combining marks. Text with none of these returns unchanged after one pass over its bytes, with no allocation. Otherwise every byte
// that is not UTF-8 becomes U+FFFD first, so the bytes on either side of a removed character never join into a new character.
func unhide(text string) string {
	if !hides(text) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == '\r' && (i+1 == len(text) || text[i+1] != '\n'), r >= 0x80 && r <= 0x9f:
			// Left out: the write position stays where it is, and no C1 control reaches the terminal
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteString(text[i : i+size])
		}
		i += size
	}
	return term.StripToolMetadata(b.String())
}

// hides reports whether text holds anything unhide removes. It reads bytes, not characters, and stops only at a byte that can start one of
// them: a carriage return, the lead byte of a C1 control (C2 80 to C2 9F), of a bidirectional control (E2 80 AA to E2 80 AE and E2 81 A6
// to E2 81 A9) and of a TAG character (F3 A0 80 80 to F3 A0 81 BF), and the lead byte of the black flag, where it passes over an emoji tag
// sequence whole.
func hides(text string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c > '\r' && c < 0xc2 {
			continue
		}
		rest := text[i:]
		switch c {
		case '\r':
			if len(rest) == 1 || rest[1] != '\n' {
				return true
			}
		case 0xc2:
			if len(rest) > 1 && rest[1] >= 0x80 && rest[1] <= 0x9f {
				return true
			}
		case 0xe2:
			if len(rest) > 2 && (rest[1] == 0x80 && rest[2] >= 0xaa && rest[2] <= 0xae || rest[1] == 0x81 && rest[2] >= 0xa6 && rest[2] <= 0xa9) {
				return true
			}
		case 0xf0:
			if n := flagLen(rest); n > 0 {
				i += n - 1
			}
		case 0xf3:
			if len(rest) > 3 && rest[1] == 0xa0 && (rest[2] == 0x80 || rest[2] == 0x81) && rest[3] >= 0x80 && rest[3] <= 0xbf {
				return true
			}
		}
	}
	return false
}

// flagLen returns the length in bytes of the emoji tag sequence that text starts with, or 0 when it starts with none. It is the sequence
// that term.StripTags keeps whole: the black flag (F0 9F 8F B4), one or more tag spec characters U+E0020 to U+E007E (F3 A0 80 A0 to F3 A0
// 81 BE) and the cancel tag U+E007F (F3 A0 81 BF).
func flagLen(text string) int {
	if !strings.HasPrefix(text, "\U0001F3F4") {
		return 0
	}
	for i := 4; i+4 <= len(text) && text[i] == 0xf3 && text[i+1] == 0xa0; i += 4 {
		b2, b3 := text[i+2], text[i+3]
		if b2 == 0x81 && b3 == 0xbf {
			if i > 4 {
				return i + 4
			}
			return 0
		}
		if !(b2 == 0x80 && b3 >= 0xa0 && b3 <= 0xbf || b2 == 0x81 && b3 >= 0x80 && b3 <= 0xbe) {
			return 0
		}
	}
	return 0
}
