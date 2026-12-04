package gfx

import (
	"encoding/base64"
	"hash/maphash"
	"image"
	"image/color"
	"io"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/mosaic"
)

const (
	// Cells a picture takes at most in a transcript, as alpha has them: drawn in pixels, larger than in text blocks, its text staying legible
	pixelCols, pixelRows = 120, 20
	blockCols, blockRows = 64, 16
	// Layouts kept awake, the least recently shown going to sleep first (alpha's 48), and layouts kept asleep
	layoutsKept, sleepersKept = 48, 1024
	// Pictures of bytes kept to be found again by their bytes
	picturesKept = 64
	// Most pixels a picture is handed at to a terminal that scales it, kitty taking more than iTerm2 keeps up with (alpha's). Sixel is
	// drawn at the pixels of its cells
	pixelsKitty, pixelsITerm = 1.0e6, 0.3e6
	// Most of the bytes of a picture handed as base64 text read on the UI loop for its size
	headRead = 256 << 10
)

// Seed of the sums pictures of bytes are known by
var seed = maphash.MakeSeed()

// The pictures of a terminal: those of the bytes of a file by their sum, the order they were last asked for in, the layouts made of them
// the least recently shown first, those of a way drawn by position by the mark of their cells and those of kitty by the low three bytes of
// their image ids, the count of marks given out, where their bytes are written and how the program hears they came ready, the mode of the
// setting, the work under way and the count of layouts that came ready
type gallery struct {
	mode     string
	pictures map[pictureKey]*Picture
	asked    []pictureKey
	layouts  []*layout
	marks    map[uint32]*layout
	ids      map[uint32]*layout
	mark     uint32
	out      io.Writer
	post     func(tea.Msg)
	workers  chan struct{}
	laid     atomic.Uint64
}

// A picture a card shows, laid out on a box of cells as the terminal draws and the setting asks. A card draws the rows Rows gives wherever
// it draws, and says nothing of how they are drawn: kitty cells are the picture, and the pictures the terminal places by position are found
// on the screen by the marks of their rows once the frame is composed, and placed where every cell of theirs survived it
type Picture struct {
	t   *Terminal
	key pictureKey
	// What it is drawn from: the bytes of an image file, the base64 text of one, or frames of four bytes a pixel, fw by fh each
	data   []byte
	text   string
	frames [][]byte
	fw, fh int
	// Below, guarded by the terminal's lock: the mode of its own, empty for the setting's. The pixels across and down it shows upright once
	// they were read, and whether the head of its text did not tell them, which the whole text tells off the UI loop. Why it can't be
	// drawn; the frame shown. The layouts made of it. And whether it was let go of
	mode     string
	w, h     int
	sized    bool
	headless bool
	err      error
	frame    int
	layouts  map[layoutKey]*layout
	closed   bool
}

// What a picture of bytes is known by: a sum of them, how many there are, and whether they are base64 text
type pictureKey struct {
	sum     uint64
	size    int
	encoded bool
}

// What a layout is made for: the box of cells, the way it is drawn, the pixels of a cell, and the surface it lies on, under text blocks
// and under sixel and iTerm2 images, which are drawn opaque over it
type layoutKey struct {
	cols, rows int
	proto      Protocol
	cw, ch     int
	surface    color.RGBA
}

// A picture laid out on a box of cells. A layout let go of past those kept sleeps: the terminal lets go of its images and it keeps its
// mark and its image ids, so the rows a card kept of it show it again once it wakes, as it is asked for or found on the screen
type layout struct {
	p   *Picture
	key layoutKey
	// Mark of the cells of a way drawn by position, image ids of kitty's frames
	mark uint32
	ids  []uint32
	reel *Reel
	// Rows of text blocks of each frame, and the marked rows a way drawn by position takes
	blocks [][]string
	marked []string
	ready  bool
	making bool
	asleep bool
	// Rows of kitty's last handed over a surface, for the frame and the surface they were made for
	over struct {
		frame   int
		surface color.RGBA
		rows    []string
	}
}

// A picture a frame shows by screen position: its box on the screen and the frame of it shown there
type Spot struct {
	X, Y, Cols, Rows int
	l                *layout
	reel             *Reel
	frame            int
}

// Pictures laid out off the UI loop came ready, or the way pictures are drawn changed: every card is drawn again
type ReadyMsg struct{}

// Writes what pictures hand the terminal to out, ahead of the next frame in the order written, and has post tell the program they came
// ready. Post is called off the UI loop
func (t *Terminal) Writing(out io.Writer, post func(tea.Msg)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gallery.out, t.gallery.post = out, post
}

// Writes the bytes to the terminal, nothing where no writer was handed
func (t *Terminal) write(raw string) {
	if raw == "" {
		return
	}
	t.mu.Lock()
	out := t.gallery.out
	t.mu.Unlock()
	if out != nil {
		io.WriteString(out, raw)
	}
}

// Tells the program that pictures came ready, off the UI loop, so a card drawing on it never waits on the program
func (t *Terminal) tell() {
	t.mu.Lock()
	post := t.gallery.post
	t.mu.Unlock()
	if post != nil {
		go post(ReadyMsg{})
	}
}

// Sets the mode pictures with none of their own are drawn in, as the setting's value names it. The cards are drawn again once it changed
func (t *Terminal) SetMode(mode string) {
	mode = Mode(mode)
	t.mu.Lock()
	changed := Mode(t.gallery.mode) != mode
	t.gallery.mode = mode
	t.mu.Unlock()
	if changed {
		t.tell()
	}
}

// The mode pictures with none of their own are drawn in
func (t *Terminal) Mode() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Mode(t.gallery.mode)
}

// Count that moves each time pictures laid out off the UI loop came ready, so a card that drew rows standing in for one draws it again; none
// for no terminal
func (t *Terminal) Laid() uint64 {
	if t == nil {
		return 0
	}
	return t.gallery.laid.Load()
}

// Picture of the bytes of an image file, the same picture for the same bytes while it is kept
func (t *Terminal) Picture(data []byte) *Picture {
	return t.interned(pictureKey{sum: maphash.Bytes(seed, data), size: len(data)}, func(p *Picture) { p.data = data })
}

// Picture of an image file handed as base64 text, such as the content of an MCP tool: the text is decoded off the UI loop as the picture
// is laid out, only its head read on the loop for its size
func (t *Terminal) Encoded(text string) *Picture {
	return t.interned(pictureKey{sum: maphash.String(seed, text), size: len(text), encoded: true}, func(p *Picture) { p.text = text })
}

// The picture known by the key, made with fill when none is kept
func (t *Terminal) interned(key pictureKey, fill func(p *Picture)) *Picture {
	t.mu.Lock()
	defer t.mu.Unlock()
	g := &t.gallery
	g.asked = append(slices.DeleteFunc(g.asked, func(k pictureKey) bool { return k == key }), key)
	if p := g.pictures[key]; p != nil {
		return p
	}
	p := &Picture{t: t, key: key, layouts: map[layoutKey]*layout{}}
	fill(p)
	if g.pictures == nil {
		g.pictures = map[pictureKey]*Picture{}
	}
	g.pictures[key] = p
	// A picture forgotten here keeps being drawn by the cards that hold it, and is made again for whoever asks by its bytes next
	for len(g.asked) > picturesKept {
		delete(g.pictures, g.asked[0])
		g.asked = g.asked[1:]
	}
	return p
}

// Picture of frames shown in turn, four bytes a pixel with straight alpha, w by h each, such as the moves of a sprite. The card lets go of
// it with Close
func (t *Terminal) Frames(frames [][]byte, w, h int) *Picture {
	p := &Picture{t: t, frames: frames, fw: w, fh: h, w: w, h: h, sized: true, layouts: map[layoutKey]*layout{}}
	if len(frames) == 0 || w <= 0 || h <= 0 {
		p.err = errEmpty
	}
	for _, frame := range frames {
		if len(frame) < w*h*4 {
			p.err = errEmpty
		}
	}
	return p
}

// Has the picture drawn as the mode says whatever the setting of the app says, as the pet's own setting has it. Empty follows the setting
func (p *Picture) Draw(mode string) {
	if mode != "" {
		mode = Mode(mode)
	}
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	p.mode = mode
}

// Shows the frame of the picture, counted from the first and around
func (p *Picture) Show(frame int) {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	p.frame = mod(frame, p.Count())
}

// Count of its frames, one for a picture of a file
func (p *Picture) Count() int {
	if p.frames != nil {
		return len(p.frames)
	}
	return 1
}

// Pixels across and down the picture shows upright, read from its head the first time, and why it can't be drawn when it can't
func (p *Picture) Size() (int, int, error) {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	p.sizeLocked()
	return p.w, p.h, p.err
}

// The way the picture is drawn now, as its mode and the terminal give it
func (p *Picture) Way() Pick {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	return p.t.pickLocked(p.modeLocked())
}

// Room a picture takes at most in a transcript the width across: 120 by 20 cells drawn in pixels and 64 by 16 in text blocks, as alpha has
// them
func (p *Picture) Inline(width int) (int, int) {
	if p.Way().Protocol == None {
		return max(min(width, blockCols), 1), blockRows
	}
	return max(min(width, pixelCols), 1), pixelRows
}

// Mode the picture is drawn in, its own otherwise the setting's
func (p *Picture) modeLocked() string {
	if p.mode != "" {
		return p.mode
	}
	return p.t.gallery.mode
}

// Reads the pixels across and down the picture shows from its head, with the lock held. A picture of text whose head does not tell is
// sized off the UI loop as it is laid out
func (p *Picture) sizeLocked() {
	if p.sized || p.err != nil || p.headless {
		return
	}
	head := p.data
	if p.data == nil {
		if p.text == "" {
			p.err = errEmpty
			return
		}
		head, _ = io.ReadAll(io.LimitReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(p.text)), headRead))
	}
	w, h, err := Dimensions(head)
	switch {
	case err == nil:
		p.w, p.h, p.sized = w, h, true
	case p.data == nil && len(head) >= headRead:
		p.headless = true
	default:
		p.err = err
	}
}

// Rows of the picture laid out at most cols by rows cells over a surface of the color, as a card draws them, and whether they are the
// picture: kitty placeholder cells, blank cells marked for the terminal to place the picture over, or block glyphs. A picture laid out off
// the UI loop the first time stands in meanwhile with blank rows of its size, false. None when pictures are off or it can't be drawn
func (p *Picture) Rows(cols, rows int, surface color.Color) ([]string, bool) {
	t := p.t
	if cols <= 0 || rows <= 0 {
		return nil, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if p.closed {
		return nil, true
	}
	pick := t.pickLocked(p.modeLocked())
	if pick.Off {
		return nil, true
	}
	p.sizeLocked()
	if p.err != nil {
		return nil, true
	}
	cw, ch, _ := t.cellLocked()
	key := layoutKey{cols: cols, rows: 1, proto: pick.Protocol, cw: cw, ch: ch}
	if p.sized {
		key.cols, key.rows = fitBox(p.w, p.h, cols, rows, cw, ch)
	}
	if pick.Protocol == KittyCells {
		key.cols, key.rows = min(key.cols, diacritics), min(key.rows, diacritics)
	}
	if pick.Protocol == None || pick.Protocol == Sixel || pick.Protocol == ITerm {
		key.surface = rgbaOf(surface)
	}
	l := p.layouts[key]
	if l == nil {
		l = &layout{p: p, key: key}
		if placed(key.proto) {
			l.mark = t.markLocked()
		}
		if key.proto == KittyCells || key.proto == KittyPlaced {
			l.ids = t.idsLocked(p.Count())
		}
		t.keepLocked(l)
	}
	t.shownLocked(l)
	if l.asleep {
		t.wakeLocked(l)
	}
	frame := mod(p.frame, p.Count())
	cells := func() []string { return placeholders(l.ids[mod(frame, len(l.ids))], key.cols, key.rows) }
	marked := func() []string { return l.marked }
	if !l.ready {
		switch {
		case !p.sized:
			return blank(key.cols, 1), false
		case key.proto == KittyCells:
			return l.lying(frame, surface, cells), false
		case l.marked != nil:
			return l.lying(frame, surface, marked), false
		}
		return blank(key.cols, key.rows), false
	}
	switch {
	case l.blocks != nil:
		return l.blocks[mod(frame, len(l.blocks))], true
	case l.marked != nil:
		return l.lying(frame, surface, marked), true
	case l.reel != nil:
		return l.lying(frame, surface, func() []string { return l.reel.Rows(frame) }), true
	}
	return nil, true
}

// Rows of a picture of kitty over the surface a card draws it on, kept for the frame and the surface: its cells take the color of the
// surface, which shows where the picture is clear and past its edge in its last cells, as the surface does under sixel and iTerm2 images,
// which are laid on it. Rows of every other way, and those over no surface, are as they were made
func (l *layout) lying(frame int, surface color.Color, rows func() []string) []string {
	if surface == nil || (l.key.proto != KittyCells && l.key.proto != KittyPlaced) {
		return rows()
	}
	bg := rgbaOf(surface)
	if l.over.rows != nil && l.over.frame == frame && l.over.surface == bg {
		return l.over.rows
	}
	made := rows()
	out := make([]string, len(made))
	for i, row := range made {
		out[i] = "\x1b[48;2;" + channels(bg) + "m" + row + "\x1b[49m"
	}
	l.over.frame, l.over.surface, l.over.rows = frame, bg, out
	return out
}

// Lets go of the picture: the terminal lets go of every image of it and every layout of it goes. It draws nothing more
func (p *Picture) Close() {
	t := p.t
	t.mu.Lock()
	p.closed = true
	var gone []*Reel
	for _, l := range p.layouts {
		gone = append(gone, t.dropLocked(l)...)
	}
	t.mu.Unlock()
	t.release(gone)
}

// Whether the way draws a picture by screen position over marked cells
func placed(p Protocol) bool { return p == KittyPlaced || p == Sixel || p == ITerm }

// Blank rows of a box of cells
func blank(cols, rows int) []string { return slices.Repeat([]string{strings.Repeat(" ", cols)}, rows) }

// Cells a picture of w by h pixels takes at its own size, or shrunk into the room with its proportions kept, never grown past its pixels,
// at cells of cw by ch pixels (alpha's)
func fitBox(w, h, cols, rows, cw, ch int) (int, int) {
	cw, ch = max(cw, 1), max(ch, 1)
	f := math.Min(1, math.Min(float64(cols*cw)/float64(max(w, 1)), float64(rows*ch)/float64(max(h, 1))))
	c := int(math.Ceil(float64(w) * f / float64(cw)))
	r := int(math.Ceil(float64(h) * f / float64(ch)))
	return min(max(c, 1), cols), min(max(r, 1), rows)
}

// The color as straight RGBA, opaque black for none
func rgbaOf(c color.Color) color.RGBA {
	if c == nil {
		return color.RGBA{A: 0xff}
	}
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 0xff}
}

// A mark of the cells of a picture placed by position no layout holds, with the lock held: the three bytes of an underline color
func (t *Terminal) markLocked() uint32 {
	g := &t.gallery
	for {
		g.mark = g.mark%0xffffff + 1
		if g.marks[g.mark] == nil {
			return g.mark
		}
	}
}

// Keeps a new layout among those of its picture and of the terminal, with the lock held
func (t *Terminal) keepLocked(l *layout) {
	g := &t.gallery
	l.p.layouts[l.key] = l
	g.layouts = append(g.layouts, l)
	if l.mark != 0 {
		if g.marks == nil {
			g.marks = map[uint32]*layout{}
		}
		g.marks[l.mark] = l
	}
	for _, id := range l.ids {
		if g.ids == nil {
			g.ids = map[uint32]*layout{}
		}
		g.ids[id&0xffffff] = l
	}
	l.asleep = true
}

// Moves a layout to the end of those kept, as the one shown last
func (t *Terminal) shownLocked(l *layout) {
	g := &t.gallery
	if n := len(g.layouts); n > 0 && g.layouts[n-1] == l {
		return
	}
	if i := slices.Index(g.layouts, l); i >= 0 {
		g.layouts = append(slices.Delete(g.layouts, i, i+1), l)
	}
}

// Lays a sleeping layout out again off the UI loop, with the lock held
func (t *Terminal) wakeLocked(l *layout) {
	if l.making {
		return
	}
	l.asleep, l.making = false, true
	g := &t.gallery
	if g.workers == nil {
		g.workers = make(chan struct{}, max(runtime.NumCPU()/2, 1))
	}
	go t.lay(l)
}

// What laying a picture out made: the reel of a way drawn in pixels, the rows of text blocks, the marked rows, what hands kitty cells their
// images, and the size of a picture that was not known before
type made struct {
	reel   *Reel
	blocks [][]string
	marked []string
	raw    string
	w, h   int
	sized  bool
	err    error
}

// Lays the picture out off the UI loop, a few at a time, then keeps what it made, lets the layouts past those kept sleep, writes what the
// terminal is handed and tells the program
func (t *Terminal) lay(l *layout) {
	t.mu.Lock()
	workers := t.gallery.workers
	p := l.p
	sized := p.sized
	t.mu.Unlock()
	workers <- struct{}{}
	m := t.build(l, sized)
	<-workers
	t.mu.Lock()
	l.making = false
	var gone []*Reel
	switch {
	case m.err != nil:
		p.err, l.ready = m.err, true
	case m.sized:
		p.w, p.h, p.sized = m.w, m.h, true
		l.ready = true
	case l.asleep || p.closed || p.layouts[l.key] != l:
		// Let go of while it was made: what was made goes with it
		if m.reel != nil {
			gone = append(gone, m.reel)
		}
		m.raw = ""
	default:
		l.reel, l.blocks, l.marked, l.ready = m.reel, m.blocks, m.marked, true
	}
	gone = append(gone, t.tidyLocked()...)
	t.mu.Unlock()
	t.write(m.raw)
	t.release(gone)
	t.gallery.laid.Add(1)
	t.tell()
}

// Lets the terminal let go of the images of the reels
func (t *Terminal) release(reels []*Reel) {
	var b strings.Builder
	for _, r := range reels {
		b.WriteString(r.Release())
	}
	t.write(b.String())
}

// Puts the layouts past those kept awake to sleep, the least recently shown first, and forgets the sleeping ones past those kept asleep,
// with the lock held. The reels whose images the terminal is to let go of
func (t *Terminal) tidyLocked() []*Reel {
	g := &t.gallery
	awake, asleep := 0, 0
	for _, l := range g.layouts {
		if l.asleep {
			asleep++
		} else {
			awake++
		}
	}
	var gone []*Reel
	for _, l := range g.layouts {
		if awake <= layoutsKept {
			break
		}
		if l.asleep || l.making {
			continue
		}
		awake--
		asleep++
		l.asleep, l.ready, l.blocks = true, false, nil
		if l.reel != nil {
			gone = append(gone, l.reel)
			l.reel = nil
		}
	}
	for i := 0; asleep > sleepersKept && i < len(g.layouts); {
		if l := g.layouts[i]; l.asleep && !l.making {
			gone = append(gone, t.dropLocked(l)...)
			asleep--
			continue
		}
		i++
	}
	return gone
}

// Forgets a layout wholly, with the lock held. Its reel, whose images the terminal is to let go of
func (t *Terminal) dropLocked(l *layout) []*Reel {
	g := &t.gallery
	if i := slices.Index(g.layouts, l); i >= 0 {
		g.layouts = slices.Delete(g.layouts, i, i+1)
	}
	if l.p.layouts[l.key] == l {
		delete(l.p.layouts, l.key)
	}
	if l.mark != 0 && g.marks[l.mark] == l {
		delete(g.marks, l.mark)
	}
	for _, id := range l.ids {
		if g.ids[id&0xffffff] == l {
			delete(g.ids, id&0xffffff)
		}
	}
	l.asleep, l.ready = true, false
	if l.reel == nil {
		return nil
	}
	reel := l.reel
	l.reel = nil
	return []*Reel{reel}
}

// Makes the layout: the picture decoded and fitted to its box, then laid out in the way of the layout. A picture of text whose size was not
// known is only sized, so the next rows asked are of its own box
func (t *Terminal) build(l *layout, sized bool) made {
	p, key := l.p, l.key
	data := p.data
	if p.frames == nil && data == nil {
		decoded, err := base64.StdEncoding.DecodeString(p.text)
		if err != nil {
			return made{err: errFormat}
		}
		data = decoded
	}
	if !sized {
		w, h, err := Dimensions(data)
		return made{w: w, h: h, sized: err == nil, err: err}
	}
	bw, bh := key.cols*key.cw, key.rows*key.ch
	tw, th := target(bw, bh, key.proto)
	var frames []*image.NRGBA
	if p.frames != nil {
		for _, frame := range p.frames {
			img := &image.NRGBA{Pix: frame[:p.fw*p.fh*4], Stride: p.fw * 4, Rect: image.Rect(0, 0, p.fw, p.fh)}
			frames = append(frames, within(img, tw, th))
		}
	} else {
		img, err := Decode(data, tw, th)
		if err != nil {
			return made{err: err}
		}
		frames = append(frames, img)
	}
	if key.proto == None {
		var m made
		for _, img := range frames {
			m.blocks = append(m.blocks, blocksOf(img, key.cols, key.rows, key.cw, key.ch, key.surface))
		}
		return m
	}
	pixels := make([][]byte, len(frames))
	for i, img := range frames {
		pixels[i] = canvas(img, tw, th, key.proto, key.surface)
	}
	reel := t.reel(key.proto, pixels, tw, th, key.cols, key.rows, l.ids)
	if reel == nil {
		return made{err: errEmpty}
	}
	m := made{reel: reel}
	if key.proto == KittyCells {
		// Kitty cells are the picture: its frames are handed over now, and the rows name them
		m.raw = reel.Show(0, 0, 0)
		return m
	}
	m.marked = markedRows(l.mark, key.cols, key.rows, key.surface, key.proto != KittyPlaced)
	return m
}

// Pixels a box of w by h pixels is handed at in the way: kitty and iTerm2 within the pixels they take, the box shrunk with its proportions
// kept. Sixel and text blocks at the box itself
func target(w, h int, proto Protocol) (int, int) {
	w, h = max(w, 1), max(h, 1)
	limit := 0.0
	switch proto {
	case KittyCells, KittyPlaced:
		limit = pixelsKitty
	case ITerm:
		limit = pixelsITerm
	}
	if limit == 0 || float64(w)*float64(h) <= limit {
		return w, h
	}
	f := math.Sqrt(limit / (float64(w) * float64(h)))
	return max(int(float64(w)*f), 1), max(int(float64(h)*f), 1)
}

// The picture within w by h pixels, shrunk with its proportions kept, never grown
func within(img *image.NRGBA, w, h int) *image.NRGBA {
	iw, ih := img.Rect.Dx(), img.Rect.Dy()
	if iw <= w && ih <= h {
		return img
	}
	f := math.Min(float64(w)/float64(iw), float64(h)/float64(ih))
	return resampled(img, max(int(math.Round(float64(iw)*f)), 1), max(int(math.Round(float64(ih)*f)), 1))
}

// Four bytes a pixel of a box of w by h pixels with the picture at its top left: the rest clear for kitty, which shows the cells under it
// there. For sixel and iTerm2 the picture laid over the surface and the rest the surface, opaque, so a frame drawn over another leaves
// nothing of it
func canvas(img *image.NRGBA, w, h int, proto Protocol, surface color.RGBA) []byte {
	out := make([]byte, w*h*4)
	opaque := proto == Sixel || proto == ITerm
	if opaque {
		for i := 0; i < len(out); i += 4 {
			out[i], out[i+1], out[i+2], out[i+3] = surface.R, surface.G, surface.B, 0xff
		}
	}
	iw, ih := min(img.Rect.Dx(), w), min(img.Rect.Dy(), h)
	for y := range ih {
		src := img.Pix[y*img.Stride : y*img.Stride+iw*4]
		dst := out[y*w*4 : y*w*4+iw*4]
		if !opaque {
			copy(dst, src)
			continue
		}
		for x := 0; x < iw*4; x += 4 {
			a := int(src[x+3])
			for k := range 3 {
				dst[x+k] = uint8((int(src[x+k])*a + int(dst[x+k])*(255-a) + 127) / 255)
			}
		}
	}
	return out
}

// Rows of block glyphs of a picture over cols by rows cells of cw by ch pixels, at its top left over the surface: each cell the glyph and
// the two colors of pkg/ui/mosaic closest to the samples under it, a cell the picture leaves clear a blank
func blocksOf(img *image.NRGBA, cols, rows, cw, ch int, surface color.RGBA) []string {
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
				b.WriteString("38;2;" + channels(cell.Fg))
			} else {
				b.WriteString("39")
			}
			if cell.Bg.A > 0 {
				b.WriteString(";48;2;" + channels(cell.Bg))
			} else {
				b.WriteString(";49")
			}
			b.WriteString("m" + cell.Glyph)
		}
		b.WriteString("\x1b[m")
		out[y] = b.String()
	}
	return out
}

// The red, green and blue of a color as an SGR's parameters
func channels(c color.RGBA) string {
	return strconv.Itoa(int(c.R)) + ";" + strconv.Itoa(int(c.G)) + ";" + strconv.Itoa(int(c.B))
}

// Rows of blank cells marked by the underline color the mark names, which no underline shows: the cells a picture is placed over by
// position, found on the screen by Spots. Under sixel and iTerm2 they are of the surface the layout is made for. Under kitty, whose
// layout is the same on every surface, of no color, the surface each card draws them on given them as it asks for them (lying)
func markedRows(mark uint32, cols, rows int, surface color.RGBA, filled bool) []string {
	open := "\x1b[58;2;" + strconv.Itoa(int(mark>>16&0xff)) + ";" + strconv.Itoa(int(mark>>8&0xff)) + ";" + strconv.Itoa(int(mark&0xff))
	if filled {
		open += ";48;2;" + channels(surface)
	}
	return slices.Repeat([]string{open + "m" + strings.Repeat(" ", cols) + "\x1b[m"}, rows)
}

// Mark of a cell of a picture placed by position, false for any other cell: a blank of one cell with an underline color and no underline
func markOf(c *uv.Cell) (uint32, bool) {
	if c == nil || c.Style.UnderlineColor == nil || c.Style.Underline != uv.UnderlineNone || c.Width != 1 || c.Content != " " {
		return 0, false
	}
	r, g, b, _ := c.Style.UnderlineColor.RGBA()
	return r>>8<<16 | g>>8<<8 | b>>8, true
}

// Reports whether a cell is of a picture: a kitty placeholder or a cell marked for a picture placed by position. Its colors name the picture,
// so nothing that tints cells changes them
func Pictured(c *uv.Cell) bool {
	_, marked := markOf(c)
	return marked || Placeholder(c)
}

// Image id low three bytes of a kitty placeholder cell name, from the color of the cell
func idOf(c *uv.Cell) (uint32, bool) {
	if !Placeholder(c) || c.Style.Fg == nil {
		return 0, false
	}
	r, g, b, _ := c.Style.Fg.RGBA()
	return r>>8<<16 | g>>8<<8 | b>>8, true
}

// The pictures a composed frame shows that the terminal places by screen position: each box of marked cells whose every cell survived the
// composing of the frame, at its top left. Every layout found on the screen, kitty cells among them, counts as shown, and one that sleeps
// wakes, so a card's kept rows show it again
func (t *Terminal) Spots(lines []uv.Line) []Spot {
	t.mu.Lock()
	defer t.mu.Unlock()
	g := &t.gallery
	if len(g.marks) == 0 && len(g.ids) == 0 {
		return nil
	}
	var spots []Spot
	seen := map[*layout]bool{}
	for y, line := range lines {
		for x := range line {
			c := &line[x]
			var l *layout
			if mark, ok := markOf(c); ok {
				l = g.marks[mark]
			} else if id, ok := idOf(c); ok {
				l = g.ids[id]
			}
			if l == nil || seen[l] {
				continue
			}
			seen[l] = true
			t.shownLocked(l)
			if l.asleep {
				t.wakeLocked(l)
				continue
			}
			if l.mark == 0 || !l.ready || l.reel == nil || !intact(lines, x, y, l.key.cols, l.key.rows, l.mark) {
				continue
			}
			spots = append(spots, Spot{X: x, Y: y, Cols: l.key.cols, Rows: l.key.rows, l: l, reel: l.reel, frame: mod(l.p.frame, l.reel.Frames())})
		}
	}
	return spots
}

// Whether every cell of a box holds the mark
func intact(lines []uv.Line, x, y, cols, rows int, mark uint32) bool {
	if y+rows > len(lines) {
		return false
	}
	for r := y; r < y+rows; r++ {
		if x+cols > len(lines[r]) {
			return false
		}
		for c := x; c < x+cols; c++ {
			if m, ok := markOf(&lines[r][c]); !ok || m != mark {
				return false
			}
		}
	}
	return true
}

// Whether two spots are the same picture over the same box, whatever frame each shows
func (s Spot) Same(o Spot) bool {
	return s.reel == o.reel && s.X == o.X && s.Y == o.Y && s.Cols == o.Cols && s.Rows == o.Rows
}

// Places the picture of the spot where it is on the screen, writing it to the terminal: nothing once its layout slept or went
func (t *Terminal) Place(s Spot) {
	t.mu.Lock()
	live := s.l != nil && s.l.reel == s.reel && !s.l.asleep
	t.mu.Unlock()
	if live {
		t.write(s.reel.Show(s.frame, s.X, s.Y))
	}
}

// Takes the picture of the spot off the screen, writing it to the terminal: a kitty placement deleted, the cells of a sixel or iTerm2
// image written blank, which the next frame writes as they are
func (t *Terminal) TakeDown(s Spot) {
	if s.reel != nil {
		t.write(s.reel.TakeDown())
	}
}

// Lets go of what pictures keep, as the memory of the process nears what it may use: the least recently shown half of the layouts awake
// sleeps, or all of them, the terminal letting go of their images. The rows cards kept of them wake them as they show again
func (t *Terminal) Shed(all bool) {
	t.mu.Lock()
	g := &t.gallery
	var awake []*layout
	for _, l := range g.layouts {
		if !l.asleep && !l.making {
			awake = append(awake, l)
		}
	}
	if !all {
		awake = awake[:len(awake)/2]
	}
	var gone []*Reel
	for _, l := range awake {
		l.asleep, l.ready, l.blocks = true, false, nil
		if l.reel != nil {
			gone = append(gone, l.reel)
			l.reel = nil
		}
	}
	t.mu.Unlock()
	t.release(gone)
}

// Lets the terminal let go of every image of every picture and takes every picture placed by position off the screen, as the app quits;
// nothing is drawn after it
func (t *Terminal) Release() {
	t.mu.Lock()
	g := &t.gallery
	var gone []*Reel
	for _, l := range slices.Clone(g.layouts) {
		gone = append(gone, t.dropLocked(l)...)
		l.p.closed = true
	}
	t.mu.Unlock()
	t.release(gone)
}
