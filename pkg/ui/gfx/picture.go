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
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

const (
	// pixelCols and pixelRows cap the cells for a picture drawn in pixels in a transcript, and blockCols and blockRows cap the cells for a
	// picture drawn in text blocks, matching alpha. A pixel picture gets more room so that its text stays legible
	pixelCols, pixelRows = 120, 20
	blockCols, blockRows = 64, 16
	// layoutsKept is the number of layouts kept awake, matching the 48 in alpha. Past that number, layouts fall asleep in least recently
	// shown order. sleepersKept is the number of layouts kept asleep
	layoutsKept, sleepersKept = 48, 1024
	// picturesKept is the number of byte pictures kept so that the same bytes find the same picture again
	picturesKept = 64
	// pixelsKitty and pixelsITerm cap the pixel count for a picture sent to a terminal that scales the picture, matching alpha. Kitty keeps
	// up with more pixels than iTerm2. Sixel is drawn at the pixel size of its cells
	pixelsKitty, pixelsITerm = 1.0e6, 0.3e6
	// headRead caps the bytes that the UI loop decodes from a base64 picture to read its size
	headRead = 256 << 10
)

// seed seeds the byte sums that identify byte pictures
var seed = maphash.MakeSeed()

// gallery keeps a terminal's pictures. pictures finds a picture by its file bytes' sum, and asked keeps the order the pictures were last
// asked for in. layouts lists every layout in the order they were last shown. marks finds a layout drawn by position by any mark on its
// cells, and ids finds a kitty layout by the low three bytes of any image id it uses. mark is the last mark given out. out and post are
// where the pictures write their bytes and how the program hears that they came ready. mode is the setting's mode, workers limits the work
// in progress, and laid counts the layouts that came ready. rev counts the changes to the layouts a frame can show, and turned counts the
// frame changes the pictures made: a stage looks through a frame again only after rev moved, and draws the pictures at their frames again
// after turned moved.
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
	rev      uint64
	turned   uint64
}

// Picture is a picture that a card shows, laid out on a box of cells the way the terminal draws and the setting asks. A card draws the
// rows from Rows wherever it draws them, and does nothing else for them. Kitty cells are the picture. A picture the terminal places by
// position is found in each composed frame by its cell marks, and drawn with that frame over its visible cells.
type Picture struct {
	t   *Terminal
	key pictureKey
	// data, text and frames are the picture source: the bytes of an image file, the base64 text for an image file, or frames with four
	// bytes per pixel, fw by fh each
	data   []byte
	text   string
	frames [][]byte
	fw, fh int
	// The terminal lock guards the fields below. mode is the picture's own mode, and an empty mode follows the setting. w and h are the
	// upright pixel size, and sized reports whether they were read. headless reports whether the head of the text did not give the size,
	// so the full text gives it off the UI loop. err explains why the picture cannot be drawn, frame is the frame shown, layouts lists the
	// layouts made from the picture, and closed reports whether the picture was released
	mode     string
	w, h     int
	sized    bool
	headless bool
	err      error
	frame    int
	layouts  map[layoutKey]*layout
	closed   bool
}

// pictureKey identifies a byte picture: the sum of its bytes, the byte count, and whether the bytes are base64 text
type pictureKey struct {
	sum     uint64
	size    int
	encoded bool
}

// layoutKey identifies a layout: the box of cells, the drawing protocol, the cell size in pixels, and the surface color under text blocks
// and under sixel and iTerm2 images, which are drawn opaque over the surface
type layoutKey struct {
	cols, rows int
	proto      Protocol
	cw, ch     int
	surface    color.RGBA
}

// layout is a picture laid out on a box of cells. A released layout beyond the layouts kept awake sleeps: the terminal releases its
// images, and the layout keeps its marks and its image ids, so the rows a card kept show the picture again once the layout wakes, when it
// is asked for or found on the screen.
type layout struct {
	p   *Picture
	key layoutKey
	// mark is the first mark for a layout drawn by position, which takes three marks for each row in its box (marks). ids are the image ids
	// for kitty's frames.
	mark uint32
	ids  []uint32
	reel *Reel
	// blocks has the text block rows for each frame, and marked has the marked rows for a protocol that draws by position
	blocks [][]string
	marked []string
	ready  bool
	making bool
	asleep bool
	// over keeps the kitty rows last given out over a surface, with that surface
	over struct {
		surface color.RGBA
		rows    []string
	}
}

// ReadyMsg reports that pictures laid out off the UI loop are ready, or that the picture drawing mode changed. Every card is drawn again
type ReadyMsg struct{}

// Writing sets the writer and the notifier for pictures. Pictures write their terminal bytes to out ahead of the next frame, in write
// order, and call post to tell the program that pictures are ready. Post is called off the UI loop
func (t *Terminal) Writing(out io.Writer, post func(tea.Msg)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gallery.out, t.gallery.post = out, post
}

// write writes raw to the terminal writer, and does nothing when no writer is set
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

// tell posts ReadyMsg to the program off the UI loop, so a card drawing on the UI loop never waits on the program
func (t *Terminal) tell() {
	t.mu.Lock()
	post := t.gallery.post
	t.mu.Unlock()
	if post != nil {
		go post(ReadyMsg{})
	}
}

// SetMode sets the drawing mode for pictures without their own mode, from the setting value. The cards are drawn again when the mode
// changes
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

// Mode returns the drawing mode for pictures without their own mode
func (t *Terminal) Mode() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Mode(t.gallery.mode)
}

// Laid returns a count that moves each time pictures laid out off the UI loop are ready, so a card that drew temporary rows for a picture
// draws the picture again. It returns 0 when t is nil
func (t *Terminal) Laid() uint64 {
	if t == nil {
		return 0
	}
	return t.gallery.laid.Load()
}

// Picture returns the picture for the image file bytes in data, and the same picture for the same bytes while the gallery keeps it
func (t *Terminal) Picture(data []byte) *Picture {
	return t.interned(pictureKey{sum: maphash.Bytes(seed, data), size: len(data)}, func(p *Picture) { p.data = data })
}

// Encoded returns the picture for an image file given as base64 text, such as MCP tool content. The text is decoded off the UI loop when
// the picture is laid out, and the UI loop reads only its head for the size
func (t *Terminal) Encoded(text string) *Picture {
	return t.interned(pictureKey{sum: maphash.String(seed, text), size: len(text), encoded: true}, func(p *Picture) { p.text = text })
}

// interned returns the picture for key, and makes it with fill when the gallery has no such picture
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

// Frames returns a picture of frames shown in turn, with four bytes per pixel and straight alpha, w by h each, such as sprite moves. The
// card releases the picture with Close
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

// Draw makes the picture use mode regardless of the app setting, for example for the pet's own setting. An empty mode follows the app
// setting
func (p *Picture) Draw(mode string) {
	if mode != "" {
		mode = Mode(mode)
	}
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	p.mode = mode
}

// Show shows one of the picture's frames, counted from the first and around, and reports whether the rows from Rows changed with it.
//
// Only text blocks draw each frame in different rows, so only for text blocks does the card that draws the rows draw again. Kitty cells
// and a picture the terminal places by position keep their rows from frame to frame: the kit draws the new frame with the next frame the
// window writes, and writes only that picture. So a card that animates a picture calls Show on its own clock, wherever it draws, and
// draws again only when Show reports true. Any message the window takes writes the next frame, so the animation's own tick is enough.
func (p *Picture) Show(frame int) bool {
	t := p.t
	t.mu.Lock()
	defer t.mu.Unlock()
	frame = mod(frame, p.Count())
	if frame == p.frame {
		return false
	}
	p.frame = frame
	t.gallery.turned++
	pick := t.pickLocked(p.modeLocked())
	return !pick.Off && pick.Protocol == None
}

// Count returns the number of frames, or 1 for a picture made from a file
func (p *Picture) Count() int {
	if p.frames != nil {
		return len(p.frames)
	}
	return 1
}

// Size returns the upright width and height in pixels, read from the picture head the first time, or an error that explains why the
// picture cannot be drawn
func (p *Picture) Size() (int, int, error) {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	p.sizeLocked()
	return p.w, p.h, p.err
}

// Way returns the current drawing pick for the picture, from its mode and the terminal
func (p *Picture) Way() Pick {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	return p.t.pickLocked(p.modeLocked())
}

// Inline returns the maximum room for a picture in a transcript width cells wide: 120 by 20 cells drawn in pixels and 64 by 16 in text
// blocks, matching alpha
func (p *Picture) Inline(width int) (int, int) {
	if p.Way().Protocol == None {
		return max(min(width, blockCols), 1), blockRows
	}
	return max(min(width, pixelCols), 1), pixelRows
}

// modeLocked returns the picture's own mode, or the setting mode when the picture has no mode
func (p *Picture) modeLocked() string {
	if p.mode != "" {
		return p.mode
	}
	return p.t.gallery.mode
}

// sizeLocked reads the upright pixel size from the picture head, with the lock held. A base64 picture with a head that does not give the
// size is sized off the UI loop when it is laid out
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

// Rows returns the picture's rows laid out within cols by rows cells over a surface in the given color, the way a card draws them, and
// whether they are the picture: kitty U+10EEEE cells, blank cells marked for the terminal to place the picture over, or block glyphs.
// While a picture is laid out off the UI loop the first time, Rows returns blank rows in its size and reports false. It returns nil when
// pictures are off or the picture can't be drawn.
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
			l.mark = t.markLocked(marks(key.rows))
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
	// Kitty cells always identify the first frame, whatever frame shows: the renderer writes them in the shown frame's color (Pictures)
	cells := func() []string { return imageCells(l.ids[0], key.cols, key.rows) }
	marked := func() []string { return l.marked }
	if !l.ready {
		switch {
		case !p.sized:
			return blank(key.cols, 1), false
		case key.proto == KittyCells:
			return l.lying(surface, cells), false
		case l.marked != nil:
			return l.lying(surface, marked), false
		}
		return blank(key.cols, key.rows), false
	}
	switch {
	case l.blocks != nil:
		return l.blocks[mod(frame, len(l.blocks))], true
	case l.marked != nil:
		return l.lying(surface, marked), true
	case l.reel != nil:
		return l.lying(surface, func() []string { return l.reel.Rows(0) }), true
	}
	return nil, true
}

// lying returns the rows for a kitty picture over the surface a card draws it on, kept for that surface. Its cells take the surface's
// color, which shows where the picture is clear and past its edge in its last cells, the same way the surface shows under sixel and
// iTerm2 images laid over it. Rows for every other way, and rows over no surface, are returned unchanged.
func (l *layout) lying(surface color.Color, rows func() []string) []string {
	if surface == nil || (l.key.proto != KittyCells && l.key.proto != KittyPlaced) {
		return rows()
	}
	bg := rgbaOf(surface)
	if l.over.rows != nil && l.over.surface == bg {
		return l.over.rows
	}
	made := rows()
	out := make([]string, len(made))
	for i, row := range made {
		out[i] = "\x1b[48;2;" + channels(bg) + "m" + row + "\x1b[49m"
	}
	l.over.surface, l.over.rows = bg, out
	return out
}

// Close releases the picture. The terminal releases every image for the picture and drops every picture layout. The picture draws
// nothing after that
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

// placed reports whether protocol p draws a picture by screen position over marked cells
func placed(p Protocol) bool { return p == KittyPlaced || p == Sixel || p == ITerm }

// blank returns blank rows for a box of cols by rows cells
func blank(cols, rows int) []string { return slices.Repeat([]string{strings.Repeat(" ", cols)}, rows) }

// fitBox returns the cells that a picture of w by h pixels takes at its own size, or shrunk into the room with its proportions kept,
// never grown past its pixels, for cells of cw by ch pixels, matching alpha
func fitBox(w, h, cols, rows, cw, ch int) (int, int) {
	cw, ch = max(cw, 1), max(ch, 1)
	f := math.Min(1, math.Min(float64(cols*cw)/float64(max(w, 1)), float64(rows*ch)/float64(max(h, 1))))
	c := int(math.Ceil(float64(w) * f / float64(cw)))
	r := int(math.Ceil(float64(h) * f / float64(ch)))
	return min(max(c, 1), cols), min(max(r, 1), rows)
}

// rgbaOf returns c as opaque straight RGBA, or opaque black when c is nil
func rgbaOf(c color.Color) color.RGBA {
	if c == nil {
		return color.RGBA{A: 0xff}
	}
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 0xff}
}

// The kinds of mark in a box row: the row's first cell, the cells between, and the row's last cell. A cell's mark is the layout's first
// mark, plus three for each row above the cell, plus the cell's kind. So a cell found on the screen tells its row, and at either end of
// the row, its column.
const (
	markFirst = iota
	markMiddle
	markLast
	markKinds
)

// marks returns the number of marks a box with that many rows takes.
func marks(rows int) int { return markKinds * rows }

// kindAt returns the mark kind for a column in a row that is cols wide. A row one column wide has only its first cell.
func kindAt(col, cols int) int {
	switch {
	case col == 0:
		return markFirst
	case col == cols-1:
		return markLast
	}
	return markMiddle
}

// markLocked returns the first of n free consecutive marks, with the lock held. A mark is the three bytes of an underline color, never
// zero. The layouts kept awake and asleep use a small share of the marks, so a free run is always found.
func (t *Terminal) markLocked(n int) uint32 {
	g := &t.gallery
	for {
		first := g.mark%0xffffff + 1
		if first+uint32(n)-1 > 0xffffff {
			g.mark = 0
			continue
		}
		free := true
		for i := range uint32(n) {
			if g.marks[first+i] != nil {
				free, g.mark = false, first+i
				break
			}
		}
		if free {
			g.mark = first + uint32(n) - 1
			return first
		}
	}
}

// keepLocked keeps a new layout in its picture's layouts and the terminal's layouts, with the lock held.
func (t *Terminal) keepLocked(l *layout) {
	g := &t.gallery
	l.p.layouts[l.key] = l
	g.layouts = append(g.layouts, l)
	if l.mark != 0 {
		if g.marks == nil {
			g.marks = map[uint32]*layout{}
		}
		for i := range uint32(marks(l.key.rows)) {
			g.marks[l.mark+i] = l
		}
	}
	for _, id := range l.ids {
		if g.ids == nil {
			g.ids = map[uint32]*layout{}
		}
		g.ids[id&0xffffff] = l
	}
	l.asleep = true
}

// shownLocked moves l to the end of the kept layouts, which marks it as the layout shown last
func (t *Terminal) shownLocked(l *layout) {
	g := &t.gallery
	if n := len(g.layouts); n > 0 && g.layouts[n-1] == l {
		return
	}
	if i := slices.Index(g.layouts, l); i >= 0 {
		g.layouts = append(slices.Delete(g.layouts, i, i+1), l)
	}
}

// wakeLocked lays a sleeping layout out again off the UI loop, with the lock held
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

// made is the result of laying a picture out: the reel for a way drawn in pixels, the rows of text blocks, the marked rows, and the size
// of a picture with an unknown size until then.
type made struct {
	reel   *Reel
	blocks [][]string
	marked []string
	w, h   int
	sized  bool
	err    error
}

// lay lays the picture out off the UI loop, a few at a time, then keeps the result, puts the layouts past the kept number to sleep, sends
// the frames of kitty cells to the terminal and tells the program.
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
	raw := ""
	switch {
	case m.err != nil:
		p.err, l.ready = m.err, true
	case m.sized:
		p.w, p.h, p.sized = m.w, m.h, true
		l.ready = true
	case l.asleep || p.closed || p.layouts[l.key] != l:
		// The layout went to sleep or was dropped while it was being made, so the new reel is released too
		if m.reel != nil {
			gone = append(gone, m.reel)
		}
	default:
		l.reel, l.blocks, l.marked, l.ready = m.reel, m.blocks, m.marked, true
		// Kitty cells are the picture: its frames are sent now, and its rows identify them
		if l.reel != nil && l.reel.proto == KittyCells {
			raw = l.reel.send()
		}
	}
	gone = append(gone, t.tidyLocked()...)
	t.gallery.rev++
	t.mu.Unlock()
	t.write(raw)
	t.release(gone)
	t.gallery.laid.Add(1)
	t.tell()
}

// release makes the terminal release the images for reels
func (t *Terminal) release(reels []*Reel) {
	var b strings.Builder
	for _, r := range reels {
		b.WriteString(r.Release())
	}
	t.write(b.String())
}

// tidyLocked puts the layouts past the number kept awake to sleep, the least recently shown first, and forgets the sleeping layouts past
// the number kept asleep, with the lock held. It returns the reels with images the terminal is to release.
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
		g.rev++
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

// dropLocked forgets a layout entirely, with the lock held. It returns the layout's reel, with images the terminal is to release.
func (t *Terminal) dropLocked(l *layout) []*Reel {
	g := &t.gallery
	g.rev++
	if i := slices.Index(g.layouts, l); i >= 0 {
		g.layouts = slices.Delete(g.layouts, i, i+1)
	}
	if l.p.layouts[l.key] == l {
		delete(l.p.layouts, l.key)
	}
	for i := range uint32(marks(l.key.rows)) {
		if l.mark != 0 && g.marks[l.mark+i] == l {
			delete(g.marks, l.mark+i)
		}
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

// build makes the layout: the picture decoded and fitted to its box, then laid out the layout's way. A text picture with an unknown size
// is only sized, so the next rows asked for use its own box.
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
	if key.proto != KittyCells {
		m.marked = markedRows(l.mark, key.cols, key.rows, key.surface, key.proto != KittyPlaced)
	}
	return m
}

// target returns the pixels for a box w by h pixels in the given way. Kitty and iTerm2 take the box shrunk to the pixels they accept, with
// its proportions kept, and text blocks take the box itself. Sixel takes the box cut to whole bands of six pixel rows: a terminal draws a
// sixel image in whole bands, and a band past the box's last row would cover the row under it, or scroll the screen from the last row.
func target(w, h int, proto Protocol) (int, int) {
	w, h = max(w, 1), max(h, 1)
	limit := 0.0
	switch proto {
	case KittyCells, KittyPlaced:
		limit = pixelsKitty
	case ITerm:
		limit = pixelsITerm
	case Sixel:
		if h >= sixelBand {
			h -= h % sixelBand
		}
	}
	if limit == 0 || float64(w)*float64(h) <= limit {
		return w, h
	}
	f := math.Sqrt(limit / (float64(w) * float64(h)))
	return max(int(float64(w)*f), 1), max(int(float64(h)*f), 1)
}

// within shrinks img to fit within w by h pixels with its proportions kept, and never grows it
func within(img *image.NRGBA, w, h int) *image.NRGBA {
	iw, ih := img.Rect.Dx(), img.Rect.Dy()
	if iw <= w && ih <= h {
		return img
	}
	f := math.Min(float64(w)/float64(iw), float64(h)/float64(ih))
	return resampled(img, max(int(math.Round(float64(iw)*f)), 1), max(int(math.Round(float64(ih)*f)), 1))
}

// canvas returns a w by h pixel box with four bytes per pixel and the picture at its top left. For kitty, the rest of the box is clear,
// and kitty shows the cells under the clear pixels. For sixel and iTerm2, the picture is blended over the surface and the rest of the box
// is the opaque surface, so a frame drawn over another frame hides the earlier frame completely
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

// blocksOf returns block glyph rows for img over cols by rows cells of cw by ch pixels, at the top left over the surface. Each cell gets
// the mosaic glyph and two colors closest to the samples under the cell, and a cell that the picture leaves clear stays blank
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

// channels returns the red, green and blue values in c as SGR parameters
func channels(c color.RGBA) string {
	return strconv.Itoa(int(c.R)) + ";" + strconv.Itoa(int(c.G)) + ";" + strconv.Itoa(int(c.B))
}

// markedRows returns rows of blank cells marked by underline colors, which no underline shows: the cells a picture is placed over by
// position, found on the screen by Scan. In each row, the first cell, the cells between and the last cell carry their kind's mark for
// that row (kindAt). Under sixel and iTerm2 the cells have the surface color the layout is made for. Under kitty, with one layout for
// every surface, they have no color, and lying gives them the surface each card asks for.
func markedRows(mark uint32, cols, rows int, surface color.RGBA, filled bool) []string {
	open := func(m uint32) string {
		seq := "\x1b[58;2;" + strconv.Itoa(int(m>>16&0xff)) + ";" + strconv.Itoa(int(m>>8&0xff)) + ";" + strconv.Itoa(int(m&0xff))
		if filled {
			seq += ";48;2;" + channels(surface)
		}
		return seq + "m"
	}
	out := make([]string, rows)
	for row := range rows {
		first := mark + uint32(markKinds*row)
		var b strings.Builder
		b.WriteString(open(first + markFirst))
		b.WriteByte(' ')
		if cols > 2 {
			b.WriteString(open(first + markMiddle))
			b.WriteString(strings.Repeat(" ", cols-2))
		}
		if cols > 1 {
			b.WriteString(open(first + markLast))
			b.WriteByte(' ')
		}
		b.WriteString("\x1b[m")
		out[row] = b.String()
	}
	return out
}

// markOf returns the mark on a cell placed by position, and false on any other cell. A cell placed by position is a blank one cell wide
// with an underline color and no underline.
func markOf(c *uv.Cell) (uint32, bool) {
	if c == nil || c.Style.UnderlineColor == nil || c.Style.Underline != uv.UnderlineNone || c.Width != 1 || c.Content != " " {
		return 0, false
	}
	r, g, b, _ := c.Style.UnderlineColor.RGBA()
	return r>>8<<16 | g>>8<<8 | b>>8, true
}

// Pictured reports whether a cell belongs to a picture: a kitty U+10EEEE cell or a cell marked for a picture placed by position. Its colors
// identify the picture, so nothing that tints cells changes them, and any cell drawn over it belongs to no picture.
func Pictured(c *uv.Cell) bool {
	_, marked := markOf(c)
	return marked || ImageCell(c)
}

// idOf returns the low three bytes of the image id that a kitty U+10EEEE cell identifies by its color.
func idOf(c *uv.Cell) (uint32, bool) {
	if !ImageCell(c) || c.Style.Fg == nil {
		return 0, false
	}
	r, g, b, _ := c.Style.Fg.RGBA()
	return r>>8<<16 | g>>8<<8 | b>>8, true
}

// Spot is a picture placed by position, the way a composed frame shows it: its box's top left cell on the screen, which may lie past an
// edge, the box size, the visible parts of the box, and the picture.
type Spot struct {
	X, Y, Cols, Rows int
	// parts are the rectangles of visible box cells, in box cells. It is nil when the whole box shows.
	parts []image.Rectangle
	l     *layout
	reel  *Reel
}

// Scene is what a composed frame shows: the pictures placed by position, and the kitty cell layouts.
type Scene struct {
	spots []Spot
	cells []*layout
}

// run is a run of cells from one box row drawn by position, found side by side in a screen row: the screen row, the columns from x0 up to
// x1, the box row, and the kinds of the run's first and last cells.
type run struct {
	y, x0, x1, row int
	first, last    int
}

// runAt returns the run of cells from one row in the layout's box that starts at the column: cells side by side marked for the same row,
// with a first cell only at the run's start and a last cell only at its end.
func (g *gallery) runAt(line uv.Line, x, y int, l *layout, mark uint32) run {
	at := int(mark - l.mark)
	r := run{y: y, x0: x, x1: x + 1, row: at / markKinds, first: at % markKinds, last: at % markKinds}
	for r.last != markLast && r.x1 < len(line) {
		m, ok := markOf(&line[r.x1])
		if !ok || g.marks[m] != l {
			break
		}
		next := int(m - l.mark)
		if next/markKinds != r.row || next%markKinds == markFirst {
			break
		}
		r.last = next % markKinds
		r.x1++
	}
	return r
}

// origin returns the screen column where a run's box starts, known when the run includes the box's first or last cell.
func (r run) origin(cols int) (int, bool) {
	switch {
	case r.first == markFirst:
		return r.x0, true
	case r.last == markLast:
		return r.x1 - cols, true
	}
	return 0, false
}

// fits reports whether the run lies in a box that starts at the screen column, with each end of the run being the kind of cell that the
// box has in that column.
func (r run) fits(x0, cols int) bool {
	c0, c1 := r.x0-x0, r.x1-x0
	return c0 >= 0 && c1 <= cols && c1 > c0 && kindAt(c0, cols) == r.first && kindAt(c1-1, cols) == r.last
}

// spotsOf groups the runs found on the screen for a layout into the boxes they show, by the top left cell each run puts its box at. A run
// with neither end of its row joins the one box on its rows that fits it, and is dropped where no box or several boxes fit it. A run
// that does not fit the box its own ends point to is dropped: its cells were moved apart from the rest of the box, so they tell nothing
// true about the box position.
func spotsOf(l *layout, runs []run) []Spot {
	cols, rows := l.key.cols, l.key.rows
	type corner struct{ x, y int }
	boxes := map[corner][]run{}
	var order []corner
	var loose []run
	for _, r := range runs {
		x0, known := r.origin(cols)
		switch {
		case !known:
			loose = append(loose, r)
			continue
		case !r.fits(x0, cols):
			continue
		}
		at := corner{x0, r.y - r.row}
		if _, seen := boxes[at]; !seen {
			order = append(order, at)
		}
		boxes[at] = append(boxes[at], r)
	}
	for _, r := range loose {
		var fit []corner
		for _, at := range order {
			if at.y == r.y-r.row && r.fits(at.x, cols) {
				fit = append(fit, at)
			}
		}
		if len(fit) == 1 {
			boxes[fit[0]] = append(boxes[fit[0]], r)
		}
	}
	spots := make([]Spot, 0, len(order))
	for _, at := range order {
		spots = append(spots, Spot{X: at.x, Y: at.y, Cols: cols, Rows: rows, parts: parts(boxes[at], at.x, at.y, cols, rows), l: l, reel: l.reel})
	}
	return spots
}

// parts returns rectangles that cover the box cells the runs show, in box cells, nil when the runs show the whole box. Each rectangle is
// a run in a row, grown down over the rows that show the same run.
func parts(runs []run, x0, y0, cols, rows int) []image.Rectangle {
	shown := make([]bool, cols*rows)
	n := 0
	for _, r := range runs {
		for x := r.x0; x < r.x1; x++ {
			if i := (r.y-y0)*cols + x - x0; !shown[i] {
				shown[i] = true
				n++
			}
		}
	}
	if n == cols*rows {
		return nil
	}
	var out []image.Rectangle
	for row := range rows {
		for c := 0; c < cols; {
			if !shown[row*cols+c] {
				c++
				continue
			}
			end := c
			for end < cols && shown[row*cols+end] {
				end++
			}
			bottom := row + 1
			for bottom < rows && spans(shown[bottom*cols:(bottom+1)*cols], c, end) {
				bottom++
			}
			for r := row; r < bottom; r++ {
				clear(shown[r*cols+c : r*cols+end])
			}
			out = append(out, image.Rect(c, row, end, bottom))
			c = end
		}
	}
	return out
}

// spans reports whether a box row shows every cell from the column c up to end, and neither cell beside them.
func spans(line []bool, c, end int) bool {
	if c > 0 && line[c-1] || end < len(line) && line[end] {
		return false
	}
	return !slices.Contains(line[c:end], false)
}

// Scan looks through a composed frame for the pictures it shows. A picture placed by position is found by its cell marks: each mark
// identifies its layout, its box row, and whether the cell is the row's first or last cell. So each box in the frame is found with its
// visible cells, however much of it something covers or an edge cuts. Every layout found counts as shown, and a sleeping layout wakes,
// so a card's kept rows show the picture again. Kitty cells with frames the terminal no longer has, such as after the session was given
// back, have their frames sent again ahead of the frame.
func (t *Terminal) Scan(lines []uv.Line) Scene {
	t.mu.Lock()
	g := &t.gallery
	if len(g.marks) == 0 && len(g.ids) == 0 {
		t.mu.Unlock()
		return Scene{}
	}
	var scene Scene
	var found []*layout
	runs := map[*layout][]run{}
	cells := map[*layout]bool{}
	var raw strings.Builder
	for y, line := range lines {
		for x := 0; x < len(line); {
			c := &line[x]
			if mark, ok := markOf(c); ok {
				if l := g.marks[mark]; l != nil {
					r := g.runAt(line, x, y, l, mark)
					if _, known := runs[l]; !known {
						found = append(found, l)
					}
					runs[l] = append(runs[l], r)
					x = r.x1
					continue
				}
			} else if id, ok := idOf(c); ok {
				if l := g.ids[id]; l != nil && !cells[l] {
					cells[l] = true
					t.shownLocked(l)
					switch {
					case l.asleep:
						t.wakeLocked(l)
					case l.ready && l.reel != nil && l.key.proto == KittyCells:
						raw.WriteString(l.reel.send())
						scene.cells = append(scene.cells, l)
					}
				}
			}
			x++
		}
	}
	for _, l := range found {
		t.shownLocked(l)
		switch {
		case l.asleep:
			t.wakeLocked(l)
		case l.ready && l.reel != nil:
			scene.spots = append(scene.spots, spotsOf(l, runs[l])...)
		}
	}
	t.mu.Unlock()
	t.write(raw.String())
	return scene
}

// Pictures turns what a frame shows into what the renderer draws with it: each picture placed by position at its shown frame, over its
// visible box cells, and the colors that move each picture in kitty cells to its shown frame. Kitty placed crops its image to the
// visible parts of a box. Sixel and iTerm2 draw an image whole or not at all, so a box with a cell that something covers or an edge cuts
// is not drawn until the whole box shows again.
func (t *Terminal) Pictures(scene Scene) tty.Pictures {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out tty.Pictures
	placements := map[*Reel]int{}
	for _, s := range scene.spots {
		l := s.l
		if l.reel != s.reel || l.asleep || !l.ready {
			continue
		}
		out.Placed = s.reel.pictures(out.Placed, s, mod(l.p.frame, s.reel.Frames()), placements)
	}
	for _, l := range scene.cells {
		if l.reel == nil || l.asleep || len(l.ids) < 2 {
			continue
		}
		if frame := mod(l.p.frame, len(l.ids)); frame > 0 {
			if out.Swaps == nil {
				out.Swaps = map[tty.Color]tty.Color{}
			}
			out.Swaps[cellColor(l.ids[0])] = cellColor(l.ids[frame])
		}
	}
	return out
}

// cellColor returns the color that kitty cells use for an image id: the id's low three bytes.
func cellColor(id uint32) tty.Color { return tty.RGB(uint8(id>>16), uint8(id>>8), uint8(id)) }

// Revision returns the count of changes to the layouts a frame can show, and the count of frame changes the pictures made.
func (t *Terminal) Revision() (layouts, frames uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gallery.rev, t.gallery.turned
}

// Forget deletes every image the pictures gave the terminal, and makes each picture send its images again when it is next drawn. It is
// called when the session is given back to the shell or to a command, because a terminal may clear its images once the alternate screen
// is left. It returns the bytes that delete the images, which the renderer writes before it leaves the alternate screen.
func (t *Terminal) Forget() []byte {
	t.mu.Lock()
	var reels []*Reel
	for _, r := range t.reels {
		if !slices.Contains(reels, r) {
			reels = append(reels, r)
		}
	}
	t.gallery.rev++
	t.mu.Unlock()
	var b []byte
	for _, r := range reels {
		b = r.forget(b)
	}
	return b
}

// Wipe returns the bytes that delete every image icebath gives a kitty terminal without knowing them, by the range of image ids icebath
// gives out, for the guard to write if the program dies. It is empty where the terminal does not draw kitty's images.
func (t *Terminal) Wipe() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.drawsLocked(KittyCells) && !t.drawsLocked(KittyPlaced) {
		return ""
	}
	return t.wipe
}

// Shed releases picture memory when the process's memory nears its limit: the least recently shown half of the awake layouts sleeps, or
// every awake layout, and the terminal releases their images. The rows that cards kept wake the layouts when they show again.
func (t *Terminal) Shed(all bool) {
	t.mu.Lock()
	g := &t.gallery
	g.rev++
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

// Release makes the terminal release every image of every picture when the app quits. No picture is drawn after it, so the next frame
// takes every picture placed by position off the screen.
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
