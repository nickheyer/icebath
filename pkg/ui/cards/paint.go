package cards

import (
	"cmp"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// cells is a cell buffer measured by grapheme width, the same way the window manager draws it.
type cells struct{ *uv.Buffer }

func (cells) WidthMethod() uv.WidthMethod { return uv.WidthMethod(ansi.GraphemeWidth) }

// Painter writes text, boxes and panels into a painted card's cells in the theme.
type Painter struct {
	buf cells
	t   theme.Theme
	w   int
	h   int
}

func NewPainter(buf *uv.Buffer, t theme.Theme) *Painter {
	return &Painter{buf: cells{buf}, t: t, w: buf.Width(), h: buf.Height()}
}

// Tint tints a box toward a color by a share and keeps the text under it, for a panel over a drawing.
func (p *Painter) Tint(x, y, w, h int, bg color.Color, share float64) {
	for cy := max(y, 0); cy < min(y+h, p.h); cy++ {
		for cx := max(x, 0); cx < min(x+w, p.w); cx++ {
			c := p.buf.CellAt(cx, cy)
			if c == nil {
				continue
			}
			out := *c
			if p.t.Plain {
				out = uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: bg}}
			} else {
				out.Style.Bg = theme.Mix(cmp.Or(c.Style.Bg, p.t.Bg), bg, share)
				if c.Style.Fg != nil {
					out.Style.Fg = theme.Mix(c.Style.Fg, bg, share)
				}
			}
			p.buf.SetCell(cx, cy, &out)
		}
	}
}

// Text writes plain text at a cell in a color over whatever background is there, and returns the number of cells it took. A wide character
// takes its two cells, so the text after it never overlaps it, and a character that takes no cell on its own, such as a control or a
// joiner standing alone, is not drawn, so it never holds a column. The caller lays the text out to fit, and the buffer's right edge only
// guards against a character drawn past it.
func (p *Painter) Text(x, y int, s string, fg color.Color, bold bool) int {
	if y < 0 || y >= p.h {
		return 0
	}
	n := 0
	for _, g := range Graphemes(s) {
		gw := ansi.StringWidth(g)
		if gw == 0 {
			continue
		}
		if x+n+gw > p.w {
			break
		}
		if x+n < 0 {
			n += gw
			continue
		}
		bg := color.Color(p.t.Bg)
		if have := p.buf.CellAt(x+n, y); have != nil && have.Style.Bg != nil {
			bg = have.Style.Bg
		}
		c := uv.Cell{Content: g, Width: gw, Style: uv.Style{Fg: fg, Bg: bg}}
		if bold {
			c.Style.Attrs = uv.AttrBold
		}
		p.buf.SetCell(x+n, y, &c)
		n += gw
	}
	return n
}

// Styled draws a string styled by lipgloss into a box.
func (p *Painter) Styled(x, y, w, h int, s string) {
	if w <= 0 || h <= 0 {
		return
	}
	uv.NewStyledString(unreturned(s)).Draw(p.buf, uv.Rect(x, y, w, h))
}

// unreturned drops every carriage return that stands alone in text a card draws into its own buffer, where one would send the words
// after it back over the start of their row, and keeps the line break of a carriage return before a line feed
func unreturned(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "")
}

// panelLead is the number of cells that a panel's top edge keeps before its title and after it: the corner and one line cell, like a
// window's frame before its title. The title has a blank at each end.
const panelLead = 2

// Panel draws a bordered panel with a title over the cells, tinted by a share. The title shows whole on the top edge, or not at all when
// the edge is too narrow for it. Its body is left for the caller.
func (p *Painter) Panel(x, y, w, h int, title string, share float64) {
	t := p.t
	p.Tint(x, y, w, h, t.Surface, share)
	b := t.Border
	edge := uv.Style{Fg: t.SteelBright}
	put := func(cx, cy int, s string) {
		if cx < 0 || cy < 0 || cx >= p.w || cy >= p.h {
			return
		}
		c := p.buf.CellAt(cx, cy)
		cell := uv.Cell{Content: s, Width: 1, Style: edge}
		if c != nil {
			cell.Style.Bg = c.Style.Bg
		}
		p.buf.SetCell(cx, cy, &cell)
	}
	for i := 1; i < w-1; i++ {
		put(x+i, y, b.Top)
		put(x+i, y+h-1, b.Bottom)
	}
	for j := 1; j < h-1; j++ {
		put(x, y+j, b.Left)
		put(x+w-1, y+j, b.Right)
	}
	put(x, y, b.TopLeft)
	put(x+w-1, y, b.TopRight)
	put(x, y+h-1, b.BottomLeft)
	put(x+w-1, y+h-1, b.BottomRight)
	if room := w - 2*panelLead - 2; title != "" && ansi.StringWidth(title) <= room {
		p.Text(x+panelLead, y, " "+title+" ", t.Ice, true)
	}
}

// Lines writes lines down a box and leaves the rest of the box unchanged. The caller wraps each line to the box's width and sizes the box
// for every line, and the box only guards its edges.
func (p *Painter) Lines(x, y, w, h int, lines []string) {
	for i, line := range lines[:min(len(lines), max(h, 0))] {
		p.Styled(x, y+i, w, 1, line)
	}
}

// Graphemes returns a string's grapheme clusters, each one cell wide or wider.
func Graphemes(s string) []string {
	var out []string
	for s != "" {
		g, _ := ansi.FirstGraphemeCluster(s, ansi.GraphemeWidth)
		if g == "" {
			g = s
		}
		out = append(out, g)
		s = s[len(g):]
	}
	return out
}

// WrapIndent returns styled text wrapped to a width, with every line after the first indented by indent spaces.
func WrapIndent(text string, w, indent int) []string {
	if w <= 0 {
		return []string{text}
	}
	if indent <= 0 {
		return strings.Split(render.Wrap(text, w), "\n")
	}
	raw := strings.Split(ansi.Hardwrap(ansi.Wordwrap(text, w, ""), w, true), "\n")
	if len(raw) <= 1 {
		return raw
	}
	restW := max(w-indent, 1)
	rest := strings.Split(ansi.Hardwrap(ansi.Wordwrap(strings.Join(raw[1:], " "), restW, ""), restW, true), "\n")
	lines := append([]string{raw[0]}, rest...)
	if strings.Contains(text, "\x1b[") {
		render.Carry(lines)
	}
	pad := strings.Repeat(" ", indent)
	for i := 1; i < len(lines); i++ {
		lines[i] = pad + lines[i]
	}
	return lines
}

// WrapStyled returns text wrapped to a width in a color.
func WrapStyled(text string, w int, fg color.Color) []string {
	style := lipgloss.NewStyle().Foreground(fg)
	var out []string
	for _, l := range WrapIndent(text, w, 0) {
		out = append(out, render.Paint(style, l))
	}
	return out
}
