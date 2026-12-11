package pictures

import (
	"cmp"
	"slices"
	"strconv"
)

// sixelOpaque is the alpha threshold below which Sixel pixels remain transparent.
const sixelOpaque = 128

// SixelBand is the pixel height of a single Sixel row band.
const SixelBand = 6

// Tile holds a cursor-positioned graphics sequence at a cell offset.
type Tile struct {
	Col, Row int
	Data     []byte
}

// SixelTiles quantizes RGBA pixels to a shared palette and splits them into Sixel tiles within terminal limits.
func SixelTiles(rgba []byte, w, h, cw, ch, registers, most, tallest int) []Tile {
	if registers <= 0 || registers > 256 {
		registers = 256
	}
	counts := map[uint32]int{}
	for i := 0; i+3 < len(rgba) && i < w*h*4; i += 4 {
		if rgba[i+3] >= sixelOpaque {
			counts[uint32(rgba[i])<<16|uint32(rgba[i+1])<<8|uint32(rgba[i+2])]++
		}
	}
	palette, index := quantize(counts, registers)
	cw, ch = max(cw, 1), max(ch, 1)
	tw, th := w, h
	if most > 0 && most < w {
		tw = max(most/cw, 1) * cw
	}
	if tallest > 0 && tallest < h {
		th = max(tallest/ch, 1) * ch
	}
	var tiles []Tile
	for y0 := 0; y0 < h; y0 += th {
		high := min(th, h-y0)
		if y0+high == h && y0 > 0 && high >= SixelBand {
			high -= high % SixelBand
		}
		for x0 := 0; x0 < w; x0 += tw {
			tiles = append(tiles, Tile{Col: x0 / cw, Row: y0 / ch, Data: sixelImage(rgba, w, x0, y0, min(tw, w-x0), high, palette, index)})
		}
	}
	return tiles
}

// sixelImage encodes a w by h sub-rectangle into a single Sixel sequence.
func sixelImage(rgba []byte, stride, x0, y0, w, h int, palette []uint32, index map[uint32]int) []byte {
	out := make([]byte, 0, w*h/2+len(palette)*20)
	out = append(out, "\x1bP0;1;q\"1;1;"...)
	out = strconv.AppendInt(out, int64(w), 10)
	out = append(out, ';')
	out = strconv.AppendInt(out, int64(h), 10)
	for i, c := range palette {
		out = append(out, '#')
		out = strconv.AppendInt(out, int64(i), 10)
		out = append(out, ";2;"...)
		out = strconv.AppendInt(out, int64((int(c>>16&0xff)*100+127)/255), 10)
		out = append(out, ';')
		out = strconv.AppendInt(out, int64((int(c>>8&0xff)*100+127)/255), 10)
		out = append(out, ';')
		out = strconv.AppendInt(out, int64((int(c&0xff)*100+127)/255), 10)
	}
	bits := make([]byte, len(palette)*w)
	lo, hi := make([]int, len(palette)), make([]int, len(palette))
	for band := 0; band < h; band += 6 {
		for i := range hi {
			lo[i], hi[i] = w, -1
		}
		for dy := range min(6, h-band) {
			at := ((y0+band+dy)*stride + x0) * 4
			row := rgba[at : at+w*4]
			for x := range w {
				p := row[x*4 : x*4+4]
				if p[3] < sixelOpaque {
					continue
				}
				c := index[uint32(p[0])<<16|uint32(p[1])<<8|uint32(p[2])]
				bits[c*w+x] |= 1 << dy
				lo[c], hi[c] = min(lo[c], x), max(hi[c], x)
			}
		}
		first := true
		for c := range palette {
			if hi[c] < 0 {
				continue
			}
			if !first {
				out = append(out, '$')
			}
			first = false
			out = append(out, '#')
			out = strconv.AppendInt(out, int64(c), 10)
			out = appendRun(out, 0, lo[c])
			line := bits[c*w+lo[c] : c*w+hi[c]+1]
			run, last := 0, line[0]
			for _, v := range line {
				if v == last {
					run++
					continue
				}
				out = appendRun(out, last, run)
				run, last = 1, v
			}
			out = appendRun(out, last, run)
			clear(bits[c*w : (c+1)*w])
		}
		if band+6 < h {
			out = append(out, '-')
		}
	}
	return append(out, "\x1b\\"...)
}

// colorBox represents a median-cut RGB color bucket with pixel counts.
type colorBox struct {
	colors []uint32
	counts []int
}

// span returns the channel value range across colors at bit shift.
func (b colorBox) span(shift uint) int {
	lo, hi := 255, 0
	for _, c := range b.colors {
		v := int(c >> shift & 0xff)
		lo, hi = min(lo, v), max(hi, v)
	}
	return hi - lo
}

// quantize builds a palette of up to n colors using median cut.
func quantize(counts map[uint32]int, n int) ([]uint32, map[uint32]int) {
	colors := make([]uint32, 0, len(counts))
	for c := range counts {
		colors = append(colors, c)
	}
	slices.Sort(colors)
	index := map[uint32]int{}
	if len(colors) <= n {
		for i, c := range colors {
			index[c] = i
		}
		return colors, index
	}
	weights := make([]int, len(colors))
	for i, c := range colors {
		weights[i] = counts[c]
	}
	boxes := []colorBox{{colors: colors, counts: weights}}
	for len(boxes) < n {
		widest, shift, spread := -1, uint(0), 0
		for i, b := range boxes {
			if len(b.colors) < 2 {
				continue
			}
			for _, s := range []uint{16, 8, 0} {
				if v := b.span(s); v > spread {
					widest, shift, spread = i, s, v
				}
			}
		}
		if widest < 0 {
			break
		}
		b := boxes[widest]
		order := make([]int, len(b.colors))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(i, j int) int { return cmp.Compare(b.colors[i]>>shift&0xff, b.colors[j]>>shift&0xff) })
		total := 0
		for _, i := range order {
			total += b.counts[i]
		}
		cut, seen := 1, 0
		for k, i := range order[:len(order)-1] {
			seen += b.counts[i]
			cut = k + 1
			if 2*seen >= total {
				break
			}
		}
		var left, right colorBox
		for k, i := range order {
			if k < cut {
				left.colors, left.counts = append(left.colors, b.colors[i]), append(left.counts, b.counts[i])
			} else {
				right.colors, right.counts = append(right.colors, b.colors[i]), append(right.counts, b.counts[i])
			}
		}
		boxes[widest] = left
		boxes = append(boxes, right)
	}
	palette := make([]uint32, len(boxes))
	for i, b := range boxes {
		var r, g, bl, total int
		for k, c := range b.colors {
			weight := b.counts[k]
			r, g, bl, total = r+int(c>>16&0xff)*weight, g+int(c>>8&0xff)*weight, bl+int(c&0xff)*weight, total+weight
			index[c] = i
		}
		total = max(total, 1)
		palette[i] = uint32((r+total/2)/total)<<16 | uint32((g+total/2)/total)<<8 | uint32((bl+total/2)/total)
	}
	return palette, index
}

// SixelEncoder encodes Sixel images with a fixed Bayer-dithered palette sized to available color registers.
type SixelEncoder struct {
	registers int
	levels    [3]int
	gray      bool
	colors    int
	lut       [3][64][256]uint8
	head      []byte
	out       []byte
	bits      []byte
	lo, hi    []int
	used      []int
	xs        []int
}

// bayer8 is an 8x8 Bayer ordered-dither threshold matrix.
var bayer8 = [8][8]uint8{
	{0, 32, 8, 40, 2, 34, 10, 42},
	{48, 16, 56, 24, 50, 18, 58, 26},
	{12, 44, 4, 36, 14, 46, 6, 38},
	{60, 28, 52, 20, 62, 30, 54, 22},
	{3, 35, 11, 43, 1, 33, 9, 41},
	{51, 19, 59, 27, 49, 17, 57, 25},
	{15, 47, 7, 39, 13, 45, 5, 37},
	{63, 31, 55, 23, 61, 29, 53, 21},
}

// cube computes per-channel palette levels for registers (gray ramp below 8, extra green below 64).
func cube(registers int) (levels [3]int, gray bool) {
	if registers < 8 {
		return [3]int{max(registers, 2), 1, 1}, true
	}
	a := 2
	for (a+1)*(a+1)*(a+1) <= registers {
		a++
	}
	if a >= 4 {
		return [3]int{a, a, a}, false
	}
	g := a
	for a*(g+1)*a <= registers {
		g++
	}
	return [3]int{a, g, a}, false
}

// level maps channel value v to [0, levels-1] with Bayer dithering.
func level(v, levels, threshold int) int {
	f := float64(v)*float64(levels-1)/255 + (float64(threshold)+0.5)/64
	return min(int(f), levels-1)
}

// configure builds the palette header and lookup tables for registers (clamped to [1, 256], 0 means 256).
func (e *SixelEncoder) configure(registers int) {
	if registers <= 0 {
		registers = 256
	}
	registers = min(registers, 256)
	if e.head != nil && e.registers == registers {
		return
	}
	e.registers = registers
	e.levels, e.gray = cube(registers)
	l := e.levels
	e.colors = l[0] * l[1] * l[2]
	weight := [3]int{l[1] * l[2], l[2], 1}
	for ch := range 3 {
		for t := range 64 {
			for v := range 256 {
				e.lut[ch][t][v] = uint8(level(v, l[ch], t) * weight[ch])
			}
		}
	}
	e.head = e.head[:0]
	for i := range e.colors {
		r, g, b := i/weight[0], i/weight[1]%l[1], i%l[2]
		pr, pg, pb := percent(r, l[0]), percent(g, l[1]), percent(b, l[2])
		if e.gray {
			pg, pb = pr, pr
		}
		e.head = append(e.head, '#')
		e.head = strconv.AppendInt(e.head, int64(i), 10)
		e.head = append(e.head, ";2;"...)
		e.head = strconv.AppendInt(e.head, int64(pr), 10)
		e.head = append(e.head, ';')
		e.head = strconv.AppendInt(e.head, int64(pg), 10)
		e.head = append(e.head, ';')
		e.head = strconv.AppendInt(e.head, int64(pb), 10)
	}
	e.bits, e.lo, e.hi = nil, nil, nil
}

// percent converts level i to a rounded 0-100 percentage.
func percent(i, levels int) int {
	if levels <= 1 {
		return 0
	}
	return (i*100 + (levels-1)/2) / (levels - 1)
}

// Encode splits an RGB frame into Sixel tiles covering cols by rows cells within maxW by maxH.
func (e *SixelEncoder) Encode(raw []byte, w, h, cols, rows, cw, ch, registers, maxW, maxH int) []Tile {
	e.configure(registers)
	W, H := cols*cw, rows*ch
	if cap(e.xs) < W {
		e.xs = make([]int, W)
	}
	e.xs = e.xs[:W]
	for X := range W {
		e.xs[X] = min(X*w/W, w-1) * 3
	}
	tc, tr := cols, rows
	if maxW > 0 {
		tc = max(maxW/cw, 1)
	}
	if maxH > 0 {
		tr = max(maxH/ch, 1)
	}
	var tiles []Tile
	for r0 := 0; r0 < rows; r0 += tr {
		for c0 := 0; c0 < cols; c0 += tc {
			e.out = e.tile(e.out[:0], raw, w, h, H, c0*cw, r0*ch, min(c0+tc, cols)*cw, min(r0+tr, rows)*ch)
			tiles = append(tiles, Tile{Col: c0, Row: r0, Data: append([]byte(nil), e.out...)})
		}
	}
	return tiles
}

// tile encodes one Sixel tile covering pixel bounds [X0, X1) by [Y0, Y1).
func (e *SixelEncoder) tile(out, raw []byte, w, h, H, X0, Y0, X1, Y1 int) []byte {
	tw, th := X1-X0, Y1-Y0
	if len(e.bits) < e.colors*tw {
		e.bits = make([]byte, e.colors*tw)
	}
	if len(e.hi) < e.colors {
		e.lo, e.hi = make([]int, e.colors), make([]int, e.colors)
		for c := range e.hi {
			e.hi[c] = -1
		}
	}
	out = append(out, "\x1bP0;1;q\"1;1;"...)
	out = strconv.AppendInt(out, int64(tw), 10)
	out = append(out, ';')
	out = strconv.AppendInt(out, int64(th), 10)
	out = append(out, e.head...)
	lr, lg, lb := &e.lut[0], &e.lut[1], &e.lut[2]
	for y0 := 0; y0 < th; y0 += 6 {
		used := e.used[:0]
		for dy := range min(6, th-y0) {
			Y := Y0 + y0 + dy
			src := raw[(Y*h/H)*w*3 : (Y*h/H+1)*w*3]
			brow := &bayer8[Y&7]
			bit := byte(1) << dy
			for x := range tw {
				X := X0 + x
				si := e.xs[X]
				t := brow[X&7]
				var c int
				if e.gray {
					c = int(lr[t][(77*int(src[si])+150*int(src[si+1])+29*int(src[si+2]))>>8])
				} else {
					c = int(lr[t][src[si]]) + int(lg[t][src[si+1]]) + int(lb[t][src[si+2]])
				}
				switch {
				case e.hi[c] < 0:
					e.lo[c], e.hi[c] = x, x
					used = append(used, c)
				case x < e.lo[c]:
					e.lo[c] = x
				case x > e.hi[c]:
					e.hi[c] = x
				}
				e.bits[c*tw+x] |= bit
			}
		}
		for k, c := range used {
			if k > 0 {
				out = append(out, '$')
			}
			out = append(out, '#')
			out = strconv.AppendInt(out, int64(c), 10)
			out = appendRun(out, 0, e.lo[c])
			row := e.bits[c*tw+e.lo[c] : c*tw+e.hi[c]+1]
			run, last := 0, row[0]
			for _, v := range row {
				if v == last {
					run++
					continue
				}
				out = appendRun(out, last, run)
				run, last = 1, v
			}
			out = appendRun(out, last, run)
			clear(row)
			e.hi[c] = -1
		}
		e.used = used
		if y0+6 < th {
			out = append(out, '-')
		}
	}
	return append(out, "\x1b\\"...)
}

// appendRun appends n sixel characters for bits, using RLE (!n) for runs longer than 3.
func appendRun(out []byte, bits byte, n int) []byte {
	if n <= 0 {
		return out
	}
	if n > 3 {
		out = append(out, '!')
		out = strconv.AppendInt(out, int64(n), 10)
		return append(out, 63+bits)
	}
	for range n {
		out = append(out, 63+bits)
	}
	return out
}
