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

// sixelOpaque is the alpha threshold for sixel, which either paints a pixel or leaves it unpainted. A sprite pixel with alpha under this
// threshold stays unpainted
const sixelOpaque = 128

// sixelBand is the number of pixel rows a sixel band draws: a terminal draws a sixel image in whole bands.
const sixelBand = 6

// reels counts the reels made, each taking the count as its serial.
var reels atomic.Uint64

// Reel is still frames of straight alpha pixels shown in turn over a box of cells, each sent to the terminal once, such as a sprite's
// animation. Kitty cells show a frame by their own color and send nothing for it, kitty placed moves its placements from frame to frame,
// and sixel and iTerm2 write the frame's bytes, encoded once, at its cell.
type Reel struct {
	t          *Terminal
	proto      Protocol
	cols, rows int
	// w and h are each frame's pixels. serial tells the reel apart from every other reel in the process.
	w, h   int
	serial uint64
	// For kitty, ids has the image id for each frame, sends has the bytes that send each frame, and grids has the cell text over each frame
	// after the first request for it
	ids   []uint32
	sends []string
	grids [][]string
	// For sixel and iTerm2, tiles has each frame as images written at cells in its box. Sixel frames are tiled to fit the maximum image
	// size that the terminal accepts
	tiles [][]tile
	// blank has the blank box rows that show under an image placed by position
	blank []string

	mu sync.Mutex
	// sent tells that kitty has the frames. gen counts the times kitty lost them, so a picture drawn after a loss gets another ID and is
	// drawn again. gone tells that the reel was released and draws nothing more.
	sent bool
	gen  uint64
	gone bool
}

// reel makes a reel from frames of four bytes a pixel, each w by h, shown over cols by rows cells through the protocol, which must be one
// the terminal draws or may draw. It returns nil without a protocol, frames or whole pixels. Its kitty frames are sent under the given
// image ids when they match the frames in number, otherwise under new ones. It encodes every frame, so it runs off the UI loop. The
// picture element makes every reel.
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

// transmit returns the bytes that send one frame to kitty: the image for the id, and for cells a placement that the cells over it
// identify. Errors are answered, so a refusal marks the protocol broken, and nothing is answered for a success.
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

// Protocol returns the drawing protocol for the reel frames
func (r *Reel) Protocol() Protocol { return r.proto }

// Frames returns the number of frames in the reel
func (r *Reel) Frames() int {
	if r.ids != nil {
		return len(r.ids)
	}
	return len(r.tiles)
}

// Size returns the reel box size in cells
func (r *Reel) Size() (cols, rows int) { return r.cols, r.rows }

// Rows returns the text for the box cells while the frame shows. For kitty cells, it returns the U+10EEEE cells that identify the frame
// image by their color. For every other protocol, it returns the blank cells under the image.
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

// This returns rows of kitty U+10EEEE cells that identify the image id: the low three bytes from the id set the cell color, and the high
// byte is the third mark in each cell. Every cell identifies its row and its column, so a run cut at either end still shows the right part
// of the image.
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

// send returns the bytes that send every frame to kitty, empty once kitty has them or the reel was released.
func (r *Reel) send() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sent || r.gone || r.ids == nil {
		return ""
	}
	r.sent = true
	return strings.Join(r.sends, "")
}

// pictures appends the pictures the renderer draws for a reel spot at the frame. Kitty placed takes one placement for each visible part
// of the box, cropped to that part and numbered among the reel's placements for the frame. Sixel and iTerm2 take the box only when the
// whole box shows.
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

// pictureID mixes into one number what makes a picture the same pixels at the same cells: the reel, the times kitty lost its frames, the
// frame, the placement, the cells and the part of the box.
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

// place appends the bytes that place the frame's image over a part of the box with the cursor at the part's top left cell, the way kitty
// placed draws: the frames are sent first when kitty does not have them, then the part's pixels are placed, scaled to its cells. Kitty
// answers a placement it refuses, so placing a lost image makes the reel send the frames again.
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

// unplace appends the bytes that delete one placement for the frame's image. The image stays.
func (r *Reel) unplace(b []byte, frame, placement int) []byte {
	return append(b, r.t.Wrap(deletePlacement(r.ids[frame], placement))...)
}

// draw appends the bytes that draw the frame with the box's top left cell at the screen cell x, y, the way sixel and iTerm2 draw: each
// tile at its cell, and sixel keeping the cursor beside the image so no line feed follows it.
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

// forget appends the bytes that delete every frame kitty has for the reel, and makes the reel send them again when it is next drawn.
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

// Release returns the bytes that delete every image for the reel from the terminal. The reel draws nothing more after it, so the next frame
// takes any picture of the reel off the screen.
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

// deletePlacement returns the kitty command that deletes one placement for an image and keeps the image. Kitty does not answer it.
func deletePlacement(id uint32, placement int) string {
	return "\x1b_Ga=d,d=i,i=" + strconv.FormatUint(uint64(id), 10) + ",p=" + strconv.Itoa(placement) + ",q=2\x1b\\"
}

// mod returns i modulo n as a value that is never negative, or 0 when n is not positive
func mod(i, n int) int {
	if n <= 0 {
		return 0
	}
	return (i%n + n) % n
}

// allocN returns image ids for n images
func (t *Terminal) allocN(n int) []uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.idsLocked(n)
}

// idsLocked returns image ids for n images, with the lock held. The ids share their high byte where n allows: kitty cells identify the
// high byte by a separate mark and the low three bytes by their color, and the renderer moves a picture in kitty cells from frame to
// frame only by changing their color.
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

// lost takes a reel when kitty answered that the image is missing, such as after kitty's storage released it: the reel sends its frames
// again when it is next drawn, and its pictures are drawn again with the next frame.
func (t *Terminal) lost(r *Reel) {
	r.mu.Lock()
	r.sent = false
	r.gen++
	r.mu.Unlock()
	t.mu.Lock()
	t.gallery.rev++
	t.mu.Unlock()
}

// refused marks the reel protocol broken after the terminal refused a reel image, and reports whether that changed what the terminal
// draws
func (t *Terminal) refused(r *Reel) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	before := t.lookLocked()
	t.broken[r.proto] = true
	return t.lookLocked() != before
}

// sixelTiles returns sixel images for pixels of four bytes, w by h, on one palette made from the image colors. The palette is limited by
// the registers (256 when unknown): it has every color when they fit, otherwise the colors median cut to fit. Past the terminal's
// image size limit, the pixels are tiled by whole cells of cw by ch pixels, each tile placed at its cell in the box. A tile above another
// has its last band covered by the tile under it, which is drawn after it. The last row of tiles is cut to whole bands, so no band runs
// past the pixels. A pixel with alpha under half is left unpainted, so the image is drawn with the background kept and the cells under it
// show through.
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

// sixelImage returns one sixel image for the w by h part of the pixels that starts at x0, y0, in rows stride pixels wide, using the
// palette colors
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

// colorBox is a median cut box of colors, with the pixel count for each color in the box
type colorBox struct {
	colors []uint32
	counts []int
}

// span returns the range for the channel at shift across the box colors
func (b colorBox) span(shift uint) int {
	lo, hi := 255, 0
	for _, c := range b.colors {
		v := int(c >> shift & 0xff)
		lo, hi = min(lo, v), max(hi, v)
	}
	return hi - lo
}

// quantize returns a palette with up to n colors for the counted colors, and the palette index for each color. When there are at most n
// colors, the palette is the colors themselves. Otherwise, a median cut repeatedly splits the box with the widest channel spread at the
// pixel that halves the box, and the palette is the weighted mean for each final box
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
