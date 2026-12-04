package gfx

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
)

// Alpha under which a pixel of a sprite is left unpainted by sixel, which draws a pixel or does not
const sixelOpaque = 128

// Still frames of straight alpha pixels shown in turn over a box of cells, each handed to the terminal once, such as the animation of a
// sprite: kitty cells show a frame by the color of the cells over it and send nothing for it, kitty placed moves one placement from frame
// to frame, sixel and iTerm2 write the frame's bytes, encoded once, at its cell
type Reel struct {
	t          *Terminal
	proto      Protocol
	cols, rows int
	// Kitty: the image id of each frame, what hands each frame over, and the text of the cells over each frame once asked for
	ids   []uint32
	sends []string
	grids [][]string
	// Sixel and iTerm2: each frame as the images written at cells of its box, sixel tiled to the largest image the terminal takes
	tiles [][]tile
	// Blank rows the box shows under an image placed by position
	blank []string

	mu sync.Mutex
	// Kitty: the frames were handed over, and the frame placed by position, -1 for none
	sent   bool
	placed int
	// Box the last frame placed by position was drawn over
	at box
}

// Reel of frames of four bytes a pixel, each w by h, shown over cols by rows cells through the protocol, which must be one the terminal
// draws or may. nil without a protocol, frames or whole pixels. Its kitty frames are handed over under the image ids given where they are
// as many as the frames, otherwise under new ones. Encodes every frame, so it is made off the UI loop. The picture element makes every reel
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
	r := &Reel{t: t, proto: p, cols: cols, rows: rows, placed: -1}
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

// What hands one frame to kitty: the image of the id, and for cells a placement of it the cells over it name. Errors answered, so a
// refusal marks the protocol broken, and nothing answered for what goes well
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

// Way the reel draws its frames
func (r *Reel) Protocol() Protocol { return r.proto }

// Count of its frames
func (r *Reel) Frames() int {
	if r.ids != nil {
		return len(r.ids)
	}
	return len(r.tiles)
}

// Cells across and down the box it draws over
func (r *Reel) Size() (cols, rows int) { return r.cols, r.rows }

// Text of the cells of the box while the frame shows: for kitty cells the placeholders that name the frame's image, in its color, for
// every other way blank cells the image is drawn over
func (r *Reel) Rows(frame int) []string {
	if r.proto != KittyCells {
		return r.blank
	}
	frame = mod(frame, len(r.ids))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.grids[frame] == nil {
		r.grids[frame] = placeholders(r.ids[frame], r.cols, r.rows)
	}
	return r.grids[frame]
}

// Rows of kitty placeholder cells naming the image of the id: its low three bytes as the color of the cells, its high byte as the third
// mark of each cell
func placeholders(id uint32, cols, rows int) []string {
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

// Escape text that shows the frame with the top left cell of the box at screen cell x, y. Kitty cells hand every frame over the first
// time and draw nothing more, their cells showing the frame. Kitty placed moves the placement onto the frame. Sixel and iTerm2 write the
// frame at its cell, again each time, so a frame drawn over since shows again
func (r *Reel) Show(frame, x, y int) string {
	frame = mod(frame, r.Frames())
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	if (r.proto == KittyCells || r.proto == KittyPlaced) && !r.sent {
		for _, send := range r.sends {
			b.WriteString(send)
		}
		r.sent = true
	}
	switch r.proto {
	case KittyPlaced:
		if r.placed >= 0 {
			b.WriteString(r.t.Wrap(deletePlacement(r.ids[r.placed])))
		}
		b.WriteString("\x1b7")
		b.WriteString(ansi.CursorPosition(x+1, y+1))
		b.WriteString(r.t.Wrap("\x1b_Ga=p,i=" + strconv.FormatUint(uint64(r.ids[frame]), 10) + ",p=1,c=" + strconv.Itoa(r.cols) + ",r=" +
			strconv.Itoa(r.rows) + ",C=1,z=1,q=1\x1b\\"))
		b.WriteString("\x1b8")
		r.placed, r.at = frame, box{x: x, y: y, cols: r.cols, rows: r.rows, set: true}
	case Sixel, ITerm:
		b.WriteString("\x1b7")
		if r.proto == Sixel {
			b.WriteString("\x1b[?8452h")
		}
		for _, tl := range r.tiles[frame] {
			b.WriteString(ansi.CursorPosition(x+tl.col+1, y+tl.row+1))
			b.Write(tl.data)
		}
		if r.proto == Sixel {
			b.WriteString("\x1b[?8452l")
		}
		b.WriteString("\x1b8")
		r.at = box{x: x, y: y, cols: r.cols, rows: r.rows, set: true}
	}
	return b.String()
}

// Whether a frame was drawn by position since the reel was last taken down, and where
func (r *Reel) Placed() (x, y int, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.at.x, r.at.y, r.at.set
}

// Escape text that takes the frame drawn by position off the screen, the frames kept to show again: the placement for kitty placed, the
// cells of the box written blank for sixel and iTerm2; empty when none is drawn or the frames are shown by cells
func (r *Reel) TakeDown() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.at.set {
		return ""
	}
	at := r.at
	r.at = box{}
	if r.proto == KittyPlaced {
		if r.placed < 0 {
			return ""
		}
		id := r.ids[r.placed]
		r.placed = -1
		return r.t.Wrap(deletePlacement(id))
	}
	var b strings.Builder
	b.WriteString("\x1b7\x1b[0m")
	for row := range at.rows {
		b.WriteString(ansi.CursorPosition(at.x+1, at.y+row+1))
		b.WriteString(strings.Repeat(" ", at.cols))
	}
	b.WriteString("\x1b8")
	return b.String()
}

// Escape text that removes every image of the reel from the terminal and the frame drawn by position from the screen. The reel shows
// nothing more after it
func (r *Reel) Release() string {
	down := r.TakeDown()
	if r.ids == nil {
		return down
	}
	r.mu.Lock()
	sent := r.sent
	r.sent = false
	r.mu.Unlock()
	r.t.mu.Lock()
	for _, id := range r.ids {
		if r.t.reels[id] == r {
			delete(r.t.reels, id)
		}
	}
	r.t.mu.Unlock()
	if !sent {
		return down
	}
	var b strings.Builder
	b.WriteString(down)
	for _, id := range r.ids {
		b.WriteString(r.t.Wrap(deleteImage(id)))
	}
	return b.String()
}

// Kitty command deleting the placement a reel moves of an image, the image kept, answered by nothing
func deletePlacement(id uint32) string {
	return "\x1b_Ga=d,d=i,i=" + strconv.FormatUint(uint64(id), 10) + ",p=1,q=2\x1b\\"
}

// Remainder of i by a positive n, never negative
func mod(i, n int) int {
	if n <= 0 {
		return 0
	}
	return (i%n + n) % n
}

// Image ids for n images
func (t *Terminal) allocN(n int) []uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.idsLocked(n)
}

// Image ids for n images, with the lock held
func (t *Terminal) idsLocked(n int) []uint32 {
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

// Marks the protocol of a reel broken once the terminal refused one of its images, reporting whether that changed what the terminal draws
func (t *Terminal) refused(r *Reel) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	before := t.lookLocked()
	t.broken[r.proto] = true
	return t.lookLocked() != before
}

// Sixel images of pixels of four bytes, w by h, on one palette of their own colors, at most as many as the registers hold (256 when
// unknown): every color when they are no more, otherwise the colors median cut into that many. Past the largest image the terminal takes,
// the pixels are tiled by whole cells of cw by ch pixels, each tile placed at its cell of the box. A pixel whose alpha is under half is
// left unpainted, the image drawn with the background kept, so the cells under it show through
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
		for x0 := 0; x0 < w; x0 += tw {
			tiles = append(tiles, tile{col: x0 / cw, row: y0 / ch, data: sixelImage(rgba, w, x0, y0, min(tw, w-x0), min(th, h-y0), palette, index)})
		}
	}
	return tiles
}

// One sixel image of the part of the pixels, w across, from x0, y0 on, w by h of it, in the colors of the palette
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

// A box of colors of a median cut, with how many pixels each color of it has
type colorBox struct {
	colors []uint32
	counts []int
}

// Range of a channel over the colors of the box, by its shift in a color
func (b colorBox) span(shift uint) int {
	lo, hi := 255, 0
	for _, c := range b.colors {
		v := int(c >> shift & 0xff)
		lo, hi = min(lo, v), max(hi, v)
	}
	return hi - lo
}

// Palette of at most n colors for the colors counted, and the place in it of each color: the colors themselves when they are no more than
// n, otherwise the mean of each box a median cut leaves, the box of the widest spread split at the pixel that halves it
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
