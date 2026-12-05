// Package mosaic draws pictures in terminal cells. A picture is laid on a canvas that holds a few samples of it for every cell, and each
// cell then takes the block glyph and the two colors that come closest to the samples under it, so an edge that crosses a cell is drawn
// inside the cell rather than smeared over it
package mosaic

import (
	"image"
	"image/color"
	"math"
	"math/bits"
)

// Samples across and down one cell, one for each eighth of a cell the block glyphs fill
const Sub = 8

const (
	// Cover under which a sample holds nothing of a picture
	faint = 1.0 / 255
	// How far the samples of a cell may be from one color, squared and summed, for the cell to be drawn in that color alone
	even = 1e-4
	// Least by which a glyph must come closer than the one before it to take its place
	closer = 1e-9
)

// Linear light of every value a file keeps a color in
var linear = func() (lut [256]float32) {
	for i := range lut {
		if v := float64(i) / 255; v <= 0.04045 {
			lut[i] = float32(v / 12.92)
		} else {
			lut[i] = float32(math.Pow((v+0.055)/1.055, 2.4))
		}
	}
	return lut
}()

// Steps the curve from linear light back to what a screen is sent is kept in, fine enough that reading between two of them is exact to
// the eye
const curveSteps = 4096

var curve = func() (lut [curveSteps + 1]float32) {
	for i := range lut {
		if v := float64(i) / curveSteps; v <= 0.0031308 {
			lut[i] = float32(v * 12.92)
		} else {
			lut[i] = float32(1.055*math.Pow(v, 1/2.4) - 0.055)
		}
	}
	return lut
}()

// What a screen is sent for linear light, both from 0 to 1
func screened(v float32) float32 {
	switch {
	case v <= 0:
		return 0
	case v >= 1:
		return 1
	}
	at := v * curveSteps
	i := int(at)
	return curve[i] + (curve[i+1]-curve[i])*(at-float32(i))
}

// A canvas of cells, Sub by Sub samples to each
type Canvas struct {
	cols, rows int
	// Every sample row by row: red, green and blue in linear light times how much of the sample the pictures cover, then that cover
	pix []float32
}

// Canvas of cols by rows cells with nothing on it
func New(cols, rows int) *Canvas {
	cols, rows = max(cols, 0), max(rows, 0)
	return &Canvas{cols: cols, rows: rows, pix: make([]float32, 4*cols*Sub*rows*Sub)}
}

// Cells across and down the canvas
func (c *Canvas) Size() (cols, rows int) { return c.cols, c.rows }

// Share of a run of pixels one sample is averaged from: the first of them and the weight of each from there on
type span struct {
	from    int
	weights []float32
}

// Shares of n pixels for t samples that divide them evenly, each sample the average of what lies under it
func spans(n, t int) []span {
	out := make([]span, t)
	scale := float64(n) / float64(t)
	for i := range out {
		lo, hi := float64(i)*scale, float64(i+1)*scale
		first, last := int(lo), min(int(math.Ceil(hi)), n)
		weights := make([]float32, 0, last-first)
		for j := first; j < last; j++ {
			weights = append(weights, float32((math.Min(hi, float64(j+1))-math.Max(lo, float64(j)))/scale))
		}
		out[i] = span{from: first, weights: weights}
	}
	return out
}

// Draws the part of a picture inside src over what the canvas holds, scaled to w samples across and h down with its top left at the
// sample x, y. Every sample is the average of the pixels under it, in linear light, so a picture many times the size of its place on the
// canvas keeps its tones. What falls outside the canvas is left out
func (c *Canvas) Draw(img *image.NRGBA, src image.Rectangle, x, y, w, h int) {
	src = src.Intersect(img.Bounds())
	if src.Empty() || w <= 0 || h <= 0 {
		return
	}
	across, down := spans(src.Dx(), w), spans(src.Dy(), h)
	// A row of pixels averaged across is kept for the next row of samples, which shares it where the two meet inside it
	line, held := make([]float32, 4*w), -1
	sum := make([]float32, 4*w)
	for ty, part := range down {
		clear(sum)
		for k, weight := range part.weights {
			if at := part.from + k; at != held {
				squeeze(line, img, src, at, across)
				held = at
			}
			for i, v := range line {
				sum[i] += v * weight
			}
		}
		c.lay(sum, x, y+ty)
	}
}

// One row of the part of a picture inside src averaged across into samples
func squeeze(line []float32, img *image.NRGBA, src image.Rectangle, row int, across []span) {
	base := img.PixOffset(src.Min.X, src.Min.Y+row)
	for tx, part := range across {
		var r, g, b, a float32
		at := base + 4*part.from
		for _, weight := range part.weights {
			p := img.Pix[at : at+4 : at+4]
			cover := float32(p[3]) / 255 * weight
			r += linear[p[0]] * cover
			g += linear[p[1]] * cover
			b += linear[p[2]] * cover
			a += cover
			at += 4
		}
		line[4*tx], line[4*tx+1], line[4*tx+2], line[4*tx+3] = r, g, b, a
	}
}

// Lays a row of samples over the canvas from the sample x, y on
func (c *Canvas) lay(line []float32, x, y int) {
	width := c.cols * Sub
	if y < 0 || y >= c.rows*Sub {
		return
	}
	for i := range len(line) / 4 {
		if x+i < 0 || x+i >= width {
			continue
		}
		over := line[4*i : 4*i+4 : 4*i+4]
		at := 4 * (y*width + x + i)
		under := c.pix[at : at+4 : at+4]
		keep := 1 - over[3]
		for k := range 4 {
			under[k] = over[k] + under[k]*keep
		}
	}
}

// A cell of a mosaic: its glyph, the color of the glyph and the color behind it. A color without alpha is none: a cell with none behind its
// glyph shows there whatever it is drawn on, and a cell with neither holds nothing of the picture
type Cell struct {
	Glyph  string
	Fg, Bg color.RGBA
}

// Reports whether the cell holds nothing of the picture
func (c Cell) Clear() bool { return c.Fg.A == 0 && c.Bg.A == 0 }

// A block glyph with the samples of a cell it fills, a bit for each from the top left across and then down, and how many they are
type block struct {
	glyph string
	fills uint64
	count int
}

// blocks lists the glyphs for drawing a cell: the halves, the quarters and the eighths from the bottom and from the left. Each glyph also
// stands for the shape left when its two colors swap, so the eighths from the top and from the right do not need their own glyphs
var blocks = func() []block {
	of := func(glyph string, in func(x, y int) bool) block {
		b := block{glyph: glyph}
		for y := range Sub {
			for x := range Sub {
				if in(x, y) {
					b.fills |= 1 << (y*Sub + x)
				}
			}
		}
		b.count = bits.OnesCount64(b.fills)
		return b
	}
	const half = Sub / 2
	out := []block{
		of("▀", func(_, y int) bool { return y < half }),
		of("▌", func(x, _ int) bool { return x < half }),
		of("▘", func(x, y int) bool { return x < half && y < half }),
		of("▝", func(x, y int) bool { return x >= half && y < half }),
		of("▖", func(x, y int) bool { return x < half && y >= half }),
		of("▗", func(x, y int) bool { return x >= half && y >= half }),
		of("▚", func(x, y int) bool { return (x < half) == (y < half) }),
	}
	for i, glyph := range []string{"▁", "▂", "▃", "", "▅", "▆", "▇"} {
		if glyph != "" {
			out = append(out, of(glyph, func(_, y int) bool { return y >= Sub-i-1 }))
		}
	}
	for i, glyph := range []string{"▏", "▎", "▍", "", "▋", "▊", "▉"} {
		if glyph != "" {
			out = append(out, of(glyph, func(x, _ int) bool { return x <= i }))
		}
	}
	return out
}()

// The canvas as rows of cells over a surface of the color: what the pictures leave uncovered shows the surface, a cell they left wholly
// uncovered is clear, and every other cell takes the glyph and the two colors closest to its samples as a screen shows them
func (c *Canvas) Cells(surface color.Color) [][]Cell {
	r, g, b, _ := surface.RGBA()
	behind := [3]float32{linear[r>>8], linear[g>>8], linear[b>>8]}
	width := c.cols * Sub
	out := make([][]Cell, c.rows)
	var samples [Sub * Sub][3]float32
	for row := range out {
		out[row] = make([]Cell, c.cols)
		for col := range out[row] {
			covered := false
			for y := range Sub {
				at := 4 * ((row*Sub+y)*width + col*Sub)
				for x := range Sub {
					p := c.pix[at+4*x : at+4*x+4 : at+4*x+4]
					covered = covered || p[3] >= faint
					keep := 1 - p[3]
					samples[y*Sub+x] = [3]float32{screened(p[0] + behind[0]*keep), screened(p[1] + behind[1]*keep), screened(p[2] + behind[2]*keep)}
				}
			}
			if !covered {
				out[row][col] = Cell{Glyph: " "}
				continue
			}
			out[row][col] = fit(&samples)
		}
	}
	return out
}

// The glyph and the two colors that come closest to the samples of a cell, one color alone for samples that are all but the same
func fit(samples *[Sub * Sub][3]float32) Cell {
	const n = Sub * Sub
	var total [3]float64
	var squares float64
	for _, s := range samples {
		for k, v := range s {
			total[k] += float64(v)
			squares += float64(v) * float64(v)
		}
	}
	best, off := -1, squares-dot(total, total)/n
	var fg, bg [3]float64
	if off > even {
		for i, b := range blocks {
			var in [3]float64
			for fills := b.fills; fills != 0; fills &= fills - 1 {
				s := samples[bits.TrailingZeros64(fills)]
				in[0], in[1], in[2] = in[0]+float64(s[0]), in[1]+float64(s[1]), in[2]+float64(s[2])
			}
			out := [3]float64{total[0] - in[0], total[1] - in[1], total[2] - in[2]}
			inside, outside := float64(b.count), float64(n-b.count)
			if err := squares - dot(in, in)/inside - dot(out, out)/outside; err < off-closer {
				best, off = i, err
				fg = [3]float64{in[0] / inside, in[1] / inside, in[2] / inside}
				bg = [3]float64{out[0] / outside, out[1] / outside, out[2] / outside}
			}
		}
	}
	if best < 0 {
		return Cell{Glyph: " ", Bg: tone([3]float64{total[0] / n, total[1] / n, total[2] / n})}
	}
	return Cell{Glyph: blocks[best].glyph, Fg: tone(fg), Bg: tone(bg)}
}

func dot(a, b [3]float64) float64 { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }

// Color of three shares from 0 to 1 as a screen is sent it
func tone(v [3]float64) color.RGBA {
	part := func(v float64) uint8 { return uint8(min(max(v, 0), 1)*255 + 0.5) }
	return color.RGBA{R: part(v[0]), G: part(v[1]), B: part(v[2]), A: 0xff}
}
