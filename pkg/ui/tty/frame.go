package tty

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Cell represents one terminal grid column; trailing columns of wide clusters have Width 0.
type Cell struct {
	Text  string
	Width uint8
	Style Style
	Link  uint32
	Rider string
	After string
}

// blankCell is an unstyled space cell.
var blankCell = Cell{Text: " ", Width: 1}

// coveredCell marks a column covered by a preceding wide cluster.
var coveredCell = Cell{}

// asciiBytes holds every ASCII byte in order, so a one-byte string for any of them is a slice of it with no allocation.
const asciiBytes = "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
	"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f" +
	"\x20\x21\x22\x23\x24\x25\x26\x27\x28\x29\x2a\x2b\x2c\x2d\x2e\x2f" +
	"\x30\x31\x32\x33\x34\x35\x36\x37\x38\x39\x3a\x3b\x3c\x3d\x3e\x3f" +
	"\x40\x41\x42\x43\x44\x45\x46\x47\x48\x49\x4a\x4b\x4c\x4d\x4e\x4f" +
	"\x50\x51\x52\x53\x54\x55\x56\x57\x58\x59\x5a\x5b\x5c\x5d\x5e\x5f" +
	"\x60\x61\x62\x63\x64\x65\x66\x67\x68\x69\x6a\x6b\x6c\x6d\x6e\x6f" +
	"\x70\x71\x72\x73\x74\x75\x76\x77\x78\x79\x7a\x7b\x7c\x7d\x7e\x7f"

// asciiText returns the one-byte string for the ASCII byte b without allocating.
func asciiText(b byte) string { return asciiBytes[b : b+1] }

// covered reports whether the cell is a trailing column of a wide cluster.
func (c *Cell) covered() bool { return c.Width == 0 }

// shown normalizes plain space cells to retain only background color.
func (c Cell) shown() Cell {
	if c.Text == " " && c.Rider == "" && c.After == "" && c.Style.Under == UnderNone && c.Style.Attrs&(AttrReverse|AttrStrike) == 0 {
		c.Style = Style{Bg: c.Style.Bg}
	}
	if c.Width == 0 {
		return coveredCell
	}
	return c
}

// sameCell reports whether two cells have identical content, style, link, and riders.
func sameCell(a, b *Cell) bool {
	if a.Width == 0 || b.Width == 0 {
		return a.Width == b.Width
	}
	return *a == *b
}

// Frame stores the WxH cell grid produced from a view.
type Frame struct {
	W, H  int
	Cells []Cell
}

// Row returns the slice of cells for row y.
func (f *Frame) Row(y int) []Cell { return f.Cells[y*f.W : (y+1)*f.W] }

// reset resizes the frame to w by h and fills it with blank cells.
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

// putCell writes c at column x in row, clearing any wide clusters it partially overlaps.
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

// parser converts ANSI view strings or pre-composed uv.Line slices into Frame cells,
// caching per-row source strings to skip re-parsing unchanged rows.
type parser struct {
	p       *ansi.Parser
	links   *linkTable
	profile colorprofile.Profile
	colors  map[Color]Color
	// Per-row caches: raw source line, reuse eligibility, last written column (-1 if none), and dirty flag.
	lines   []string
	kept    []bool
	last    []int
	changed []bool
}

// newParser creates a parser sharing the renderer's link table.
func newParser(links *linkTable) *parser {
	return &parser{p: ansi.NewParser(), links: links, profile: colorprofile.TrueColor, colors: map[Color]Color{}}
}

// forget invalidates all cached rows so the next parse processes every row.
func (ps *parser) forget() { clear(ps.kept) }

// parse fills f from content, skipping unchanged rows that start and end with clean state.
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

// rows parses content line-by-line, returning false if an escape sequence remains open across a line break.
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

// line parses a single line into row and returns updated parser state and last written coordinates.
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
					text = asciiText(seq[0])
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

// style converts pen to the terminal's color profile, preserving kitty image cell colors.
func (ps *parser) style(text string, pen Style) Style {
	if imageCell(text) && ps.profile != colorprofile.NoTTY {
		return pen
	}
	return convertStyle(pen, ps.profile, ps.colors)
}

// styleOfUV converts a uv.Style to Style while stripping AttrConceal.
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

// fillRow populates a frame row from a composed uv.Line, sanitizing cell text and stripping conceal.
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

// cellText extracts display clusters and safe riding sequences from composed cell content,
// stripping cursor/state-mutating controls and replacing invalid UTF-8 with U+FFFD.
func (ps *parser) cellText(content string) (text, rider, after string) {
	switch {
	case content == "":
		return " ", "", ""
	case len(content) == 1 && content[0] >= 0x20 && content[0] < 0x7f:
		return asciiText(content[0]), "", ""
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

// whole parses content in a single pass when an escape sequence spans multiple lines.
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
					text = asciiText(seq[0])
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

// readLink extracts the hyperlink ID for an OSC 8 payload, or 0 to close.
func (ps *parser) readLink(data []byte) uint32 {
	parts := strings.SplitN(string(data), ";", 3)
	if len(parts) != 3 {
		return 0
	}
	return ps.links.id(parts[2], parts[1])
}

// minKittyImageID is the lowest kitty image ID allocated by icebath's graphics renderers.
const minKittyImageID = 0x8000

// rideable reports whether seq is a complete graphics sequence allowed to ride on a cell:
// a sixel DCS or a direct kitty graphics transmission or placement carrying an icebath image ID.
func rideable(seq string) bool {
	n := len(seq)
	if n < 4 || seq[n-2] != ansi.ESC || seq[n-1] != '\\' {
		return false
	}
	switch {
	case strings.HasPrefix(seq, "\x1bP"):
		return sixelDCS(seq[2 : n-2])
	case strings.HasPrefix(seq, "\x1b_G"):
		return kittyGraphic(seq[3 : n-2])
	default:
		return false
	}
}

// sixelDCS reports whether a DCS body has optional numeric parameters followed by 'q'.
func sixelDCS(body string) bool {
	i := 0
	for i < len(body) && (body[i] >= '0' && body[i] <= '9' || body[i] == ';') {
		i++
	}
	return i < len(body) && body[i] == 'q'
}

// kittyGraphic reports whether an APC G body is a direct transmission or placement for an icebath image ID.
func kittyGraphic(body string) bool {
	keys := body
	if i := strings.IndexByte(keys, ';'); i >= 0 {
		keys = keys[:i]
	}
	if keys == "" {
		return false
	}
	action, trans := byte('t'), byte('d')
	var id uint64
	hasID := false
	for _, kv := range strings.Split(keys, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || len(k) != 1 || v == "" {
			return false
		}
		switch k[0] {
		case 'a':
			if len(v) != 1 {
				return false
			}
			action = v[0]
		case 't':
			if len(v) != 1 {
				return false
			}
			trans = v[0]
		case 'i':
			parsed, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return false
			}
			id, hasID = parsed, true
		}
	}
	return hasID && id >= minKittyImageID && trans == 'd' && (action == 't' || action == 'T' || action == 'p')
}

// unhide strips standalone carriage returns, C1 controls, bidirectional overrides, and non-flag TAG characters
// while preserving CRLF, emoji tag sequences, ZWJs, and combining marks.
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
			// Drop standalone CR and C1 controls.
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteString(text[i : i+size])
		}
		i += size
	}
	return term.StripToolMetadata(b.String())
}

// hides scans text bytes for any character that unhide strips, skipping valid flag tag sequences.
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

// flagLen returns the byte length of a valid emoji tag flag sequence at the start of text, or 0.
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
