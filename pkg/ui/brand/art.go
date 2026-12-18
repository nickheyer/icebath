package brand

import (
	"image/color"
	"regexp"
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/pictures/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// artTag matches banner markup tags; [/] resets colors and other tags set foreground/background colors. It is compiled on first use.
var artTag = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\[(/?)([^\[\]\n]*)\]`) })

// Text parses banner art markup into a uniform-width grid of mosaic cells, dropping blank top/bottom rows and returning nil if empty.
func Text(markup string, t theme.Theme) [][]mosaic.Cell {
	var rows [][]mosaic.Cell
	width := 0
	tags := artTag()
	for line := range strings.SplitSeq(strings.Trim(markup, "\n"), "\n") {
		var row []mosaic.Cell
		fg, bg := opaqueOr(t.Text), color.RGBA{}
		put := func(text string) {
			for text != "" {
				cluster, w := ansi.FirstGraphemeCluster(text, ansi.GraphemeWidth)
				text = text[len(cluster):]
				switch {
				case w <= 0:
				case strings.TrimSpace(cluster) == "" || cluster == "⠀":
					row = append(row, mosaic.Cell{Glyph: " ", Bg: bg})
				default:
					row = append(row, mosaic.Cell{Glyph: cluster, Fg: fg, Bg: bg})
					for range w - 1 {
						row = append(row, mosaic.Cell{Bg: bg})
					}
				}
			}
		}
		last := 0
		for _, m := range tags.FindAllStringSubmatchIndex(line, -1) {
			put(line[last:m[0]])
			last = m[1]
			if line[m[2]:m[3]] == "/" {
				fg, bg = opaqueOr(t.Text), color.RGBA{}
				continue
			}
			if ink, ground, ok := inks(line[m[4]:m[5]], t); ok {
				fg, bg = ink, ground
				continue
			}
			put(line[m[0]:m[1]])
		}
		put(line[last:])
		rows = append(rows, row)
		width = max(width, len(row))
	}
	empty := func(row []mosaic.Cell) bool {
		for _, cell := range row {
			if !cell.Clear() && strings.TrimSpace(cell.Glyph) != "" || cell.Bg.A != 0 {
				return false
			}
		}
		return true
	}
	for len(rows) > 0 && empty(rows[0]) {
		rows = rows[1:]
	}
	for len(rows) > 0 && empty(rows[len(rows)-1]) {
		rows = rows[:len(rows)-1]
	}
	if len(rows) == 0 || width == 0 {
		return nil
	}
	for i, row := range rows {
		for len(row) < width {
			row = append(row, mosaic.Cell{Glyph: " "})
		}
		rows[i] = row
	}
	return rows
}

// inks parses a banner tag's foreground and optional "on <bg>" colors from hex (#rrggbb) or theme part names.
func inks(words string, t theme.Theme) (fg, bg color.RGBA, ok bool) {
	colorOf := func(word string) (color.RGBA, bool) {
		if c, ok := theme.RGB(word); ok {
			return opaqueOr(c), true
		}
		if c, ok := t.Part(word); ok {
			return opaqueOr(c), true
		}
		return color.RGBA{}, false
	}
	ink, ground, on := strings.Cut(strings.TrimSpace(words), " on ")
	if !on && strings.HasPrefix(strings.TrimSpace(words), "on ") {
		ink, ground, on = "", strings.TrimPrefix(strings.TrimSpace(words), "on "), true
	}
	fg = opaqueOr(t.Text)
	if ink = strings.TrimSpace(ink); ink != "" {
		if fg, ok = colorOf(ink); !ok {
			return fg, bg, false
		}
	}
	if on {
		if bg, ok = colorOf(strings.TrimSpace(ground)); !ok {
			return fg, bg, false
		}
	}
	return fg, bg, true
}

// opaqueOr converts c to opaque RGBA, or zero RGBA if nil.
func opaqueOr(c color.Color) color.RGBA {
	if c == nil {
		return color.RGBA{}
	}
	return opaque(c)
}
