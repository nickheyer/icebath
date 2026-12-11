package pictures

import (
	"image"
	"image/color"
	"math"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/pictures/mosaic"
)

// BlockRows renders img into mosaic block-glyph rows over surface.
func BlockRows(img *image.NRGBA, cols, rows, cw, ch int, surface color.RGBA) []string {
	c := mosaic.New(cols, rows)
	sw := max(int(math.Round(float64(img.Rect.Dx())*mosaic.Sub/float64(max(cw, 1)))), 1)
	sh := max(int(math.Round(float64(img.Rect.Dy())*mosaic.Sub/float64(max(ch, 1)))), 1)
	c.Draw(img, img.Rect, 0, 0, min(sw, cols*mosaic.Sub), min(sh, rows*mosaic.Sub))
	cells := c.Cells(surface)
	out := make([]string, len(cells))
	for y, line := range cells {
		var b strings.Builder
		for _, cell := range line {
			if cell.Clear() {
				b.WriteString("\x1b[m ")
				continue
			}
			b.WriteString("\x1b[")
			if cell.Fg.A > 0 {
				b.WriteString("38;2;")
				b.WriteString(Channels(cell.Fg))
			} else {
				b.WriteString("39")
			}
			if cell.Bg.A > 0 {
				b.WriteString(";48;2;")
				b.WriteString(Channels(cell.Bg))
			} else {
				b.WriteString(";49")
			}
			b.WriteByte('m')
			b.WriteString(cell.Glyph)
		}
		b.WriteString("\x1b[m")
		out[y] = b.String()
	}
	return out
}

// Channels formats c as semicolon-separated RGB SGR parameters.
func Channels(c color.RGBA) string {
	return strconv.Itoa(int(c.R)) + ";" + strconv.Itoa(int(c.G)) + ";" + strconv.Itoa(int(c.B))
}
