package tty

import (
	"slices"
	"strings"

	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// One grid column, a cluster's first column holding its text and width, the rest holding width zero
type Cell struct {
	Text  string
	Width uint8
	Style Style
	Link  uint32
	Rider string
	After string
}

// Column the toolkit leaves untouched, a space in the default style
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

// Grid of cells a view asks for, rows of W columns
type Frame struct {
	W, H  int
	Cells []Cell
}

// Row y of the frame
func (f *Frame) Row(y int) []Cell { return f.Cells[y*f.W : (y+1)*f.W] }

// Blank frame of the given size, reusing the cell storage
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

// Places a cell at column x of a row, clearing the clusters it overlaps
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

// Parses view content into the frame with grapheme widths, the method the window manager composes with. It keeps the text each row was
// parsed from, so a view where only some rows changed parses only those
type parser struct {
	p       *ansi.Parser
	links   *linkTable
	profile colorprofile.Profile
	colors  map[Color]Color
	// Text each row of the frame was parsed from, whether the row may be kept while its text stays the same, the column of its last cell or
	// -1, and whether the last parse changed it
	lines   []string
	kept    []bool
	last    []int
	changed []bool
}

// Parser sharing the renderer's link table
func newParser(links *linkTable) *parser {
	return &parser{p: ansi.NewParser(), links: links, profile: colorprofile.TrueColor, colors: map[Color]Color{}}
}

// Forgets the text every row was parsed from, so the next parse reads every row again, as after the color profile changed
func (ps *parser) forget() { clear(ps.kept) }

// Fills the frame from content, lines past the height and clusters past the width left out. A row whose text is the one it was last parsed
// from, begun and ended with no style, link or sequence open, keeps its cells. The rest are parsed and marked changed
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

// Parses the content row by row, keeping each row whose text did not change, false when a sequence runs on past the end of a line, which
// only a parse of the whole content reads as the terminal does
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
// the line's end, with the last cell written and the sequence parser's state at its end.
func (ps *parser) line(row []Cell, str string, y, w, lastX, lastY int, pen Style, link uint32, rider string) (int, int, Style, uint32, string, byte) {
	var state byte
	x := 0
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
		case seq == "\r":
			x = 0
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
	if placeholder(text) && ps.profile != colorprofile.NoTTY {
		return pen
	}
	return convertStyle(pen, ps.profile, ps.colors)
}

func styleOfUV(s uv.Style) Style {
	return Style{
		Fg:    ColorOf(s.Fg),
		Bg:    ColorOf(s.Bg),
		Ul:    ColorOf(s.UnderlineColor),
		Under: uint8(s.Underline),
		Attrs: uint8(s.Attrs),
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
		text := uc.Content
		if text == "" {
			text = " "
		} else if len(text) == 1 && text[0] < 0x80 {
			text = asciiText[text[0]]
		}
		var link uint32
		if uc.Link.URL != "" {
			link = ps.links.id(uc.Link.URL, uc.Link.Params)
		}
		cw := uc.Width
		if x+cw <= w {
			putCell(row, x, Cell{Text: text, Width: uint8(cw), Style: ps.style(text, styleOfUV(uc.Style)), Link: link})
		}
		x += cw
	}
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
// marked changed and none is kept.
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
	str := content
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
		case seq == "\r":
			x = 0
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

// Link id of an OSC 8 body, zero for a closing one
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
