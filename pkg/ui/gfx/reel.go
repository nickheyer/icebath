package gfx

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"encoding/binary"
	"hash/fnv"
	"image"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// sixelOpaque is the alpha threshold below which Sixel pixels remain transparent.
const sixelOpaque = 128

// sixelBand is the pixel height of a single Sixel row band.
const sixelBand = 6

// reels assigns unique IDs to Reel instances.
var reels atomic.Uint64

// Reel manages a pre-encoded animation frame sequence across Kitty, Sixel, or iTerm2.
type Reel struct {
	t          *Terminal
	proto      Protocol
	cols, rows int
	// w and h are pixel dimensions; serial uniquely identifies the reel.
	w, h   int
	serial uint64
	// Kitty state: image IDs, transmit sequences, and cached placeholder grids.
	ids   []uint32
	sends []string
	grids [][]string
	// Sixel/iTerm2 state: per-frame tile sequences.
	tiles [][]tile
	// blank holds space rows matching the box size for placed protocols.
	blank []string

	mu sync.Mutex
	// sent tracks whether Kitty holds the frames; gen increments on eviction; gone marks release.
	sent bool
	gen  uint64
	gone bool
}

// reel pre-encodes RGBA frames into a Reel for protocol p; must run off the UI loop.
func (t *Terminal) reel(p Protocol, frames [][]byte, w, h, cols, rows int, ids []uint32) *Reel {
	if p == None || len(frames) == 0 || w <= 0 || h <= 0 || cols <= 0 || rows <= 0 {
		return nil
	}
	for _, frame := range frames {
		if len(frame) < w*h*4 {
			return nil
		}
	}
	if p == KittyCells {
		rows = min(rows, diacritics)
		cols = min(cols, diacritics)
	}
	r := &Reel{t: t, proto: p, cols: cols, rows: rows, w: w, h: h, serial: reels.Add(1)}
	r.blank = slices.Repeat([]string{strings.Repeat(" ", cols)}, rows)
	switch p {
	case KittyCells, KittyPlaced:
		r.ids = ids
		if len(ids) != len(frames) {
			r.ids = t.allocN(len(frames))
		}
		var comp bytes.Buffer
		zw, _ := zlib.NewWriterLevel(&comp, zlib.BestCompression)
		for i, frame := range frames {
			r.sends = append(r.sends, r.transmit(r.ids[i], deflate(&comp, zw, frame[:w*h*4]), w, h))
		}
		r.grids = make([][]string, len(frames))
		t.mu.Lock()
		for _, id := range r.ids {
			t.reels[id] = r
		}
		t.mu.Unlock()
	case Sixel:
		registers, most, tallest := t.sixelLimits()
		cw, ch := t.Cell()
		for _, frame := range frames {
			tiles := sixelTiles(frame[:w*h*4], w, h, cw, ch, registers, most, tallest)
			for i := range tiles {
				tiles[i].data = t.wrapBytes(tiles[i].data)
			}
			r.tiles = append(r.tiles, tiles)
		}
	case ITerm:
		var png pngEncoder
		for _, frame := range frames {
			r.tiles = append(r.tiles, []tile{{data: t.wrapBytes(itermSeq(slices.Clone(png.encodeAlpha(frame[:w*h*4], w, h)), cols, rows))}})
		}
	}
	return r
}

// transmit builds the Kitty transmit sequence for frame id, reporting errors with q=1.
func (r *Reel) transmit(id uint32, z []byte, w, h int) string {
	keys := make([]byte, 0, 96)
	keys = append(keys, "a=t,i="...)
	if r.proto == KittyCells {
		keys = append(keys[:0], "a=T,U=1,i="...)
	}
	keys = strconv.AppendUint(keys, uint64(id), 10)
	keys = append(keys, ",f=32,s="...)
	keys = strconv.AppendInt(keys, int64(w), 10)
	keys = append(keys, ",v="...)
	keys = strconv.AppendInt(keys, int64(h), 10)
	if r.proto == KittyCells {
		keys = append(keys, ",c="...)
		keys = strconv.AppendInt(keys, int64(r.cols), 10)
		keys = append(keys, ",r="...)
		keys = strconv.AppendInt(keys, int64(r.rows), 10)
	}
	keys = append(keys, ",t=d,o=z,q=1"...)
	first, rest := frameChunks(z, r.t.tmux)
	if len(rest) > 0 {
		keys = append(keys, ",m=1"...)
	}
	return r.t.Wrap("\x1b_G"+string(keys)+";"+string(first)+"\x1b\\") + string(rest)
}

// Protocol returns the reel's graphics protocol.
func (r *Reel) Protocol() Protocol { return r.proto }

// Frames returns the frame count.
func (r *Reel) Frames() int {
	if r.ids != nil {
		return len(r.ids)
	}
	return len(r.tiles)
}

// Size returns the box dimensions in cells.
func (r *Reel) Size() (cols, rows int) { return r.cols, r.rows }

// Rows returns Kitty U+10EEEE placeholder rows for frame, or blank rows for placed protocols.
func (r *Reel) Rows(frame int) []string {
	if r.proto != KittyCells {
		return r.blank
	}
	frame = mod(frame, len(r.ids))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.grids[frame] == nil {
		r.grids[frame] = imageCells(r.ids[frame], r.cols, r.rows)
	}
	return r.grids[frame]
}

// imageCells generates U+10EEEE placeholder rows encoding id in the RGB foreground and optional MSB diacritic.
func imageCells(id uint32, cols, rows int) []string {
	out := make([]string, rows)
	color := "\x1b[38;2;" + strconv.Itoa(int(id>>16&0xff)) + ";" + strconv.Itoa(int(id>>8&0xff)) + ";" + strconv.Itoa(int(id&0xff)) + "m"
	msb := int(id >> 24)
	for r := range rows {
		var b strings.Builder
		b.WriteString(color)
		for c := range cols {
			b.WriteRune(kitty.Placeholder)
			b.WriteRune(kitty.Diacritic(r))
			b.WriteRune(kitty.Diacritic(c))
			if msb != 0 {
				b.WriteRune(kitty.Diacritic(msb))
			}
		}
		b.WriteString("\x1b[39m")
		out[r] = b.String()
	}
	return out
}

// send returns Kitty transmit sequences once, or empty string if already sent or released.
func (r *Reel) send() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sent || r.gone || r.ids == nil {
		return ""
	}
	r.sent = true
	return strings.Join(r.sends, "")
}

// pictures appends tty.Picture draw/erase ops for spot at frame.
func (r *Reel) pictures(out []tty.Picture, s Spot, frame int, placements map[*Reel]int) []tty.Picture {
	r.mu.Lock()
	gen := r.gen
	r.mu.Unlock()
	switch r.proto {
	case KittyPlaced:
		parts := s.parts
		if parts == nil {
			parts = []image.Rectangle{image.Rect(0, 0, s.Cols, s.Rows)}
		}
		for _, part := range parts {
			placements[r]++
			placement := placements[r]
			at := part.Add(image.Pt(s.X, s.Y))
			out = append(out, tty.Picture{X: at.Min.X, Y: at.Min.Y, W: at.Dx(), H: at.Dy(), Cheap: true,
				ID:    pictureID(r.serial, gen, frame, placement, at, part),
				Draw:  func(b []byte) []byte { return r.place(b, frame, placement, part) },
				Erase: func(b []byte) []byte { return r.unplace(b, frame, placement) }})
		}
	case Sixel, ITerm:
		if s.parts != nil {
			return out
		}
		at := image.Rect(s.X, s.Y, s.X+s.Cols, s.Y+s.Rows)
		out = append(out, tty.Picture{X: s.X, Y: s.Y, W: s.Cols, H: s.Rows, Feeds: true,
			ID:   pictureID(r.serial, gen, frame, 0, at, image.Rectangle{}),
			Draw: func(b []byte) []byte { return r.draw(b, frame, s.X, s.Y) }})
	}
	return out
}

// pictureID hashes placement parameters into a unique frame identifier.
func pictureID(serial, gen uint64, frame, placement int, at, part image.Rectangle) uint64 {
	h := fnv.New64a()
	var b [8]byte
	for _, v := range []uint64{serial, gen, uint64(frame), uint64(placement), uint64(at.Min.X), uint64(at.Min.Y), uint64(at.Max.X),
		uint64(at.Max.Y), uint64(part.Min.X), uint64(part.Min.Y), uint64(part.Max.X), uint64(part.Max.Y)} {
		binary.LittleEndian.PutUint64(b[:], v)
		h.Write(b[:])
	}
	return h.Sum64()
}

// place appends Kitty placement commands for part, transmitting frames first if needed.
func (r *Reel) place(b []byte, frame, placement int, part image.Rectangle) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return b
	}
	if !r.sent {
		for _, send := range r.sends {
			b = append(b, send...)
		}
		r.sent = true
	}
	keys := make([]byte, 0, 96)
	keys = append(keys, "\x1b_Ga=p,i="...)
	keys = strconv.AppendUint(keys, uint64(r.ids[frame]), 10)
	keys = append(keys, ",p="...)
	keys = strconv.AppendInt(keys, int64(placement), 10)
	if part != image.Rect(0, 0, r.cols, r.rows) {
		x0, x1 := part.Min.X*r.w/r.cols, part.Max.X*r.w/r.cols
		y0, y1 := part.Min.Y*r.h/r.rows, part.Max.Y*r.h/r.rows
		for _, kv := range []struct {
			key byte
			v   int
		}{{'x', x0}, {'y', y0}, {'w', max(x1-x0, 1)}, {'h', max(y1-y0, 1)}} {
			keys = append(keys, ',', kv.key, '=')
			keys = strconv.AppendInt(keys, int64(kv.v), 10)
		}
	}
	keys = append(keys, ",c="...)
	keys = strconv.AppendInt(keys, int64(part.Dx()), 10)
	keys = append(keys, ",r="...)
	keys = strconv.AppendInt(keys, int64(part.Dy()), 10)
	keys = append(keys, ",C=1,z=1,q=1\x1b\\"...)
	return append(b, r.t.Wrap(string(keys))...)
}

// unplace appends a Kitty placement delete command.
func (r *Reel) unplace(b []byte, frame, placement int) []byte {
	return append(b, r.t.Wrap(deletePlacement(r.ids[frame], placement))...)
}

// draw appends Sixel or iTerm2 frame tiles at screen cell (x, y).
func (r *Reel) draw(b []byte, frame, x, y int) []byte {
	r.mu.Lock()
	gone := r.gone
	r.mu.Unlock()
	if gone {
		return b
	}
	if r.proto == Sixel {
		b = append(b, "\x1b[?8452h"...)
	}
	for _, tl := range r.tiles[frame] {
		b = append(b, ansi.CursorPosition(x+tl.col+1, y+tl.row+1)...)
		b = append(b, tl.data...)
	}
	if r.proto == Sixel {
		b = append(b, "\x1b[?8452l"...)
	}
	return b
}

// forget appends Kitty image delete commands and marks frames unsent.
func (r *Reel) forget(b []byte) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sent {
		return b
	}
	r.sent = false
	r.gen++
	for _, id := range r.ids {
		b = append(b, r.t.Wrap(deleteImage(id))...)
	}
	return b
}

// Release deletes terminal images and disables further drawing.
func (r *Reel) Release() string {
	r.mu.Lock()
	r.gone = true
	r.mu.Unlock()
	if r.ids == nil {
		return ""
	}
	r.t.mu.Lock()
	for _, id := range r.ids {
		if r.t.reels[id] == r {
			delete(r.t.reels, id)
		}
	}
	r.t.mu.Unlock()
	return string(r.forget(nil))
}

// deletePlacement builds a silent Kitty placement delete command.
func deletePlacement(id uint32, placement int) string {
	return "\x1b_Ga=d,d=i,i=" + strconv.FormatUint(uint64(id), 10) + ",p=" + strconv.Itoa(placement) + ",q=2\x1b\\"
}

// mod returns non-negative i % n, or 0 if n <= 0.
func mod(i, n int) int {
	if n <= 0 {
		return 0
	}
	return (i%n + n) % n
}

// allocN allocates n Kitty image IDs.
func (t *Terminal) allocN(n int) []uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.idsLocked(n)
}

// idsLocked allocates n Kitty image IDs under t.mu, sharing the MSB byte when possible.
func (t *Terminal) idsLocked(n int) []uint32 {
	if n <= 1<<24 && int(t.nextID&0xffffff)+n > 1<<24 {
		t.nextID = (t.nextID | 0xffffff) + 1
		if t.nextID < firstID {
			t.nextID = firstID
		}
	}
	ids := make([]uint32, n)
	for i := range ids {
		ids[i] = t.nextID
		t.nextID++
		if t.nextID < firstID {
			t.nextID = firstID
		}
	}
	return ids
}

// lost marks a reel's frames unsent after Kitty ENOENT and advances the layout revision.
func (t *Terminal) lost(r *Reel) {
	r.mu.Lock()
	r.sent = false
	r.gen++
	r.mu.Unlock()
	t.mu.Lock()
	t.gallery.rev++
	t.mu.Unlock()
}

// refused marks r.proto as broken and reports whether the active protocol changed.
func (t *Terminal) refused(r *Reel) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	before := t.lookLocked()
	t.broken[r.proto] = true
	return t.lookLocked() != before
}

// sixelTiles quantizes RGBA pixels to a shared palette and splits them into Sixel tiles within terminal limits.
func sixelTiles(rgba []byte, w, h, cw, ch, registers, most, tallest int) []tile {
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
	var tiles []tile
	for y0 := 0; y0 < h; y0 += th {
		high := min(th, h-y0)
		if y0+high == h && y0 > 0 && high >= sixelBand {
			high -= high % sixelBand
		}
		for x0 := 0; x0 < w; x0 += tw {
			tiles = append(tiles, tile{col: x0 / cw, row: y0 / ch, data: sixelImage(rgba, w, x0, y0, min(tw, w-x0), high, palette, index)})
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
