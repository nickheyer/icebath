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

// cells wraps a uv.Buffer with grapheme-width measurement matching the window manager.
type cells struct{ *uv.Buffer }

func (cells) WidthMethod() uv.WidthMethod { return uv.WidthMethod(ansi.GraphemeWidth) }

// Painter renders text, tinted regions, and bordered panels into an ultraviolet cell buffer.
type Painter struct {
	buf cells
	t   theme.Theme
	w   int
	h   int
}

func NewPainter(buf *uv.Buffer, t theme.Theme) *Painter {
	return &Painter{buf: cells{buf}, t: t, w: buf.Width(), h: buf.Height()}
}

// Tint blends a rectangular region toward bg by share while preserving existing text.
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

// Text writes plain text at (x, y) in fg over the existing background and returns the number of cells used, skipping zero-width runes.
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

// Styled renders a lipgloss-styled string into the specified rectangle.
func (p *Painter) Styled(x, y, w, h int, s string) {
	if w <= 0 || h <= 0 {
		return
	}
	uv.NewStyledString(unreturned(s)).Draw(p.buf, uv.Rect(x, y, w, h))
}

// unreturned strips standalone carriage returns while preserving CRLF line breaks.
func unreturned(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "")
}

// panelLead is the horizontal cell offset before a panel's top-border title.
const panelLead = 2

// Panel draws a tinted, bordered box with an optional title centered along its top edge when width permits.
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

// Lines renders pre-wrapped lines vertically inside the specified rectangle.
func (p *Painter) Lines(x, y, w, h int, lines []string) {
	for i, line := range lines[:min(len(lines), max(h, 0))] {
		p.Styled(x, y+i, w, 1, line)
	}
}

// Graphemes splits s into grapheme clusters.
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

// WrapIndent wraps styled text to width w, indenting wrapped continuation lines by indent spaces.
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

// WrapStyled wraps text to width w and applies foreground color fg to each line.
func WrapStyled(text string, w int, fg color.Color) []string {
	style := lipgloss.NewStyle().Foreground(fg)
	var out []string
	for _, l := range WrapIndent(text, w, 0) {
		out = append(out, render.Paint(style, l))
	}
	return out
}
