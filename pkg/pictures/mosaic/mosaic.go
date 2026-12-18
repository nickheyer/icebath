// Package mosaic renders images into terminal cell grids using sub-cell block glyphs and linear-light averaging.
package mosaic

import (
	"image"
	"image/color"
	"math"
	"math/bits"
	"sync"
)

// Sub is the sub-cell sample grid resolution per cell (8x8).
const Sub = 8

const (
	// faint is the coverage threshold below which a sample is treated as transparent.
	faint = 1.0 / 255
	// even is the squared color variance threshold below which a cell renders as a solid background color.
	even = 1e-4
	// closer is the minimum error improvement required to replace the best block glyph.
	closer = 1e-9
)

// linear converts 8-bit sRGB channel values to linear light, built on first use.
var linear = sync.OnceValue(func() *[256]float32 {
	var lut [256]float32
	for i := range lut {
		if v := float64(i) / 255; v <= 0.04045 {
			lut[i] = float32(v / 12.92)
		} else {
			lut[i] = float32(math.Pow((v+0.055)/1.055, 2.4))
		}
	}
	return &lut
})

// curveSteps is the lookup table resolution for linear-to-sRGB conversion.
const curveSteps = 4096

// curve converts linear light to sRGB at curveSteps+1 evenly spaced points, built on first use.
var curve = sync.OnceValue(func() *[curveSteps + 1]float32 {
	var lut [curveSteps + 1]float32
	for i := range lut {
		if v := float64(i) / curveSteps; v <= 0.0031308 {
			lut[i] = float32(v * 12.92)
		} else {
			lut[i] = float32(1.055*math.Pow(v, 1/2.4) - 0.055)
		}
	}
	return &lut
})

// screened converts linear light [0, 1] to sRGB [0, 1] via linear interpolation.
func screened(v float32) float32 {
	switch {
	case v <= 0:
		return 0
	case v >= 1:
		return 1
	}
	at := v * curveSteps
	i := int(at)
	lut := curve()
	return lut[i] + (lut[i+1]-lut[i])*(at-float32(i))
}

// Canvas is a Sub-sampled linear-light image buffer.
type Canvas struct {
	cols, rows int
	// pix stores premultiplied linear RGB and alpha coverage per sample in row-major order.
	pix []float32
}

// New creates an empty Canvas of cols by rows cells.
func New(cols, rows int) *Canvas {
	cols, rows = max(cols, 0), max(rows, 0)
	return &Canvas{cols: cols, rows: rows, pix: make([]float32, 4*cols*Sub*rows*Sub)}
}

// Size returns the canvas dimensions in cells.
func (c *Canvas) Size() (cols, rows int) { return c.cols, c.rows }

// span describes the source pixel range and weights contributing to one output sample.
type span struct {
	from    int
	weights []float32
}

// spans partitions n source pixels evenly across t output samples.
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

// Draw composites the src rectangle of img onto the canvas at sample coordinates (x, y) with size (w, h), clipping to canvas bounds.
func (c *Canvas) Draw(img *image.NRGBA, src image.Rectangle, x, y, w, h int) {
	src = src.Intersect(img.Bounds())
	if src.Empty() || w <= 0 || h <= 0 {
		return
	}
	across, down := spans(src.Dx(), w), spans(src.Dy(), h)
	// Cache the horizontally squeezed source row when consecutive output rows share it.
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

// squeeze downsamples one source image row horizontally into linear premultiplied samples.
func squeeze(line []float32, img *image.NRGBA, src image.Rectangle, row int, across []span) {
	base := img.PixOffset(src.Min.X, src.Min.Y+row)
	lut := linear()
	for tx, part := range across {
		var r, g, b, a float32
		at := base + 4*part.from
		for _, weight := range part.weights {
			p := img.Pix[at : at+4 : at+4]
			cover := float32(p[3]) / 255 * weight
			r += lut[p[0]] * cover
			g += lut[p[1]] * cover
			b += lut[p[2]] * cover
			a += cover
			at += 4
		}
		line[4*tx], line[4*tx+1], line[4*tx+2], line[4*tx+3] = r, g, b, a
	}
}

// lay alpha-blends a row of samples onto the canvas at (x, y).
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

// Cell represents a rendered mosaic cell with a glyph and foreground/background colors (zero alpha is transparent).
type Cell struct {
	Glyph  string
	Fg, Bg color.RGBA
}

// Clear reports whether the cell is completely transparent.
func (c Cell) Clear() bool { return c.Fg.A == 0 && c.Bg.A == 0 }

// block represents a Unicode block glyph and its 8x8 sample coverage bitmask.
type block struct {
	glyph string
	fills uint64
	count int
}

// blocks lists half, quarter, and eighth block glyphs (fg/bg swapping handles complementary shapes), built on first use.
var blocks = sync.OnceValue(func() []block {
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
})

// Cells converts the canvas into terminal cells over surface, selecting the best block glyph and two colors per cell.
func (c *Canvas) Cells(surface color.Color) [][]Cell {
	r, g, b, _ := surface.RGBA()
	lut := linear()
	behind := [3]float32{lut[r>>8], lut[g>>8], lut[b>>8]}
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

// fit chooses the block glyph and foreground/background colors minimizing squared error across samples.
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
	shapes := blocks()
	if off > even {
		for i, b := range shapes {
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
	return Cell{Glyph: shapes[best].glyph, Fg: tone(fg), Bg: tone(bg)}
}

func dot(a, b [3]float64) float64 { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }

// tone converts normalized sRGB channels [0, 1] into an opaque color.RGBA.
func tone(v [3]float64) color.RGBA {
	part := func(v float64) uint8 { return uint8(min(max(v, 0), 1)*255 + 0.5) }
	return color.RGBA{R: part(v[0]), G: part(v[1]), B: part(v[2]), A: 0xff}
}
