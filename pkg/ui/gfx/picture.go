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
	// pixelCols/pixelRows and blockCols/blockRows cap inline transcript image dimensions.
	pixelCols, pixelRows = 120, 20
	blockCols, blockRows = 64, 16
	// layoutsKept caps awake layouts (LRU); sleepersKept caps retained sleeping layouts.
	layoutsKept, sleepersKept = 48, 1024
	// picturesKept caps interned byte-keyed Picture instances.
	picturesKept = 64
	// pixelsKitty and pixelsITerm cap target pixel counts for terminal-scaled images.
	pixelsKitty, pixelsITerm = 1.0e6, 0.3e6
	// headRead caps prefix bytes decoded on the UI loop to inspect base64 image dimensions.
	headRead = 256 << 10
)

// seed hashes byte payloads for Picture interning.
var seed = maphash.MakeSeed()

// gallery manages interned pictures, active layouts, placement marks, and background layout workers.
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

// Picture represents an image or animation frame sequence rendered to terminal cells or placed graphics.
type Picture struct {
	t   *Terminal
	key pictureKey
	// Source payload: raw file bytes, base64 text, or RGBA frame buffers (fw by fh).
	data   []byte
	text   string
	frames [][]byte
	fw, fh int
	// Protected by t.mu.
	mode     string
	w, h     int
	sized    bool
	headless bool
	err      error
	frame    int
	layouts  map[layoutKey]*layout
	closed   bool
}

// pictureKey interns byte-backed images by hash, size, and encoding.
type pictureKey struct {
	sum     uint64
	size    int
	encoded bool
}

// layoutKey uniquely identifies a rendered layout for a given box, protocol, cell size, and background.
type layoutKey struct {
	cols, rows int
	proto      Protocol
	cw, ch     int
	surface    color.RGBA
}

// layout stores rendered rows or image reels for a Picture; evicted awake layouts sleep while retaining marks and IDs.
type layout struct {
	p   *Picture
	key layoutKey
	// mark is the base underline-color tag for placed layouts; ids are Kitty image IDs per frame.
	mark uint32
	ids  []uint32
	reel *Reel
	// blocks holds text-block rows per frame; marked holds placeholder rows for placed protocols.
	blocks [][]string
	marked []string
	ready  bool
	making bool
	asleep bool
	// over caches Kitty cell rows wrapped in the last requested background color.
	over struct {
		surface color.RGBA
		rows    []string
	}
}

// ReadyMsg notifies the program when async picture layouts complete or the graphics mode changes.
type ReadyMsg struct{}

// Writing configures the terminal output writer and notification callback for picture sequences.
func (t *Terminal) Writing(out io.Writer, post func(tea.Msg)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gallery.out, t.gallery.post = out, post
}

// write emits raw bytes to the configured terminal writer.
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

// tell posts ReadyMsg asynchronously so UI-loop callers never block.
func (t *Terminal) tell() {
	t.mu.Lock()
	post := t.gallery.post
	t.mu.Unlock()
	if post != nil {
		go post(ReadyMsg{})
	}
}

// SetMode updates the default graphics mode and triggers a redraw if changed.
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

// Mode returns the default graphics mode.
func (t *Terminal) Mode() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Mode(t.gallery.mode)
}

// Laid returns the number of completed background picture layouts.
func (t *Terminal) Laid() uint64 {
	if t == nil {
		return 0
	}
	return t.gallery.laid.Load()
}

// Picture returns an interned Picture for raw image bytes.
func (t *Terminal) Picture(data []byte) *Picture {
	return t.interned(pictureKey{sum: maphash.Bytes(seed, data), size: len(data)}, func(p *Picture) { p.data = data })
}

// Encoded returns an interned Picture for base64-encoded image bytes.
func (t *Terminal) Encoded(text string) *Picture {
	return t.interned(pictureKey{sum: maphash.String(seed, text), size: len(text), encoded: true}, func(p *Picture) { p.text = text })
}

// interned looks up or creates a Picture for key, evicting oldest entries beyond picturesKept.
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
	// Evicted entries remain valid for callers holding a reference; new callers recreate them.
	for len(g.asked) > picturesKept {
		delete(g.pictures, g.asked[0])
		g.asked = g.asked[1:]
	}
	return p
}

// Frames creates an animated Picture from straight-alpha RGBA frames; call Close to release.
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

// Draw overrides the graphics mode for this picture, or clears the override if empty.
func (p *Picture) Draw(mode string) {
	if mode != "" {
		mode = Mode(mode)
	}
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	p.mode = mode
}

// Show advances to frame (modulo Count) and reports whether card rows changed (true only for text blocks).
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

// Count returns the frame count (1 for static images).
func (p *Picture) Count() int {
	if p.frames != nil {
		return len(p.frames)
	}
	return 1
}

// Size returns upright pixel dimensions from header bytes, or any decode error.
func (p *Picture) Size() (int, int, error) {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	p.sizeLocked()
	return p.w, p.h, p.err
}

// Way returns the resolved Pick for this picture.
func (p *Picture) Way() Pick {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	return p.t.pickLocked(p.modeLocked())
}

// Inline returns the maximum transcript cell dimensions for width.
func (p *Picture) Inline(width int) (int, int) {
	if p.Way().Protocol == None {
		return max(min(width, blockCols), 1), blockRows
	}
	return max(min(width, pixelCols), 1), pixelRows
}

// modeLocked returns the picture's mode override or the gallery default.
func (p *Picture) modeLocked() string {
	if p.mode != "" {
		return p.mode
	}
	return p.t.gallery.mode
}

// sizeLocked parses image dimensions from header bytes under t.mu, deferring large headless base64 payloads to background workers.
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

// Rows returns cell rows for cols by rows over surface and reports whether the layout is ready.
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
	// Kitty cells always reference frame 0; frame swaps update foreground colors in Pictures.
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

// lying wraps Kitty rows with the card's background color so transparent/partial edge cells match.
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

// Close marks the picture closed, drops its layouts, and releases terminal images.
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

// placed reports whether protocol p positions images over underline-marked cells.
func placed(p Protocol) bool { return p == KittyPlaced || p == Sixel || p == ITerm }

// blank returns cols by rows space-filled rows.
func blank(cols, rows int) []string { return slices.Repeat([]string{strings.Repeat(" ", cols)}, rows) }

// fitBox scales (w, h) pixels to fit within cols by rows cells without upscaling.
func fitBox(w, h, cols, rows, cw, ch int) (int, int) {
	cw, ch = max(cw, 1), max(ch, 1)
	f := math.Min(1, math.Min(float64(cols*cw)/float64(max(w, 1)), float64(rows*ch)/float64(max(h, 1))))
	c := int(math.Ceil(float64(w) * f / float64(cw)))
	r := int(math.Ceil(float64(h) * f / float64(ch)))
	return min(max(c, 1), cols), min(max(r, 1), rows)
}

// rgbaOf converts c to opaque RGBA, defaulting to opaque black if nil.
func rgbaOf(c color.Color) color.RGBA {
	if c == nil {
		return color.RGBA{A: 0xff}
	}
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 0xff}
}

// Cell mark offsets within each row to identify row index and left/right edges.
const (
	markFirst = iota
	markMiddle
	markLast
	markKinds
)

// marks returns the total underline-color marks needed for rows.
func marks(rows int) int { return markKinds * rows }

// kindAt returns markFirst, markMiddle, or markLast for col in a row of width cols.
func kindAt(col, cols int) int {
	switch {
	case col == 0:
		return markFirst
	case col == cols-1:
		return markLast
	}
	return markMiddle
}

// markLocked allocates n consecutive non-zero 24-bit underline-color marks.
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

// keepLocked registers layout l in the picture and gallery tables.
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

// shownLocked moves l to the MRU end of gallery.layouts.
func (t *Terminal) shownLocked(l *layout) {
	g := &t.gallery
	if n := len(g.layouts); n > 0 && g.layouts[n-1] == l {
		return
	}
	if i := slices.Index(g.layouts, l); i >= 0 {
		g.layouts = append(slices.Delete(g.layouts, i, i+1), l)
	}
}

// wakeLocked schedules a sleeping layout for background rendering.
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

// made holds the output of a background layout build.
type made struct {
	reel   *Reel
	blocks [][]string
	marked []string
	w, h   int
	sized  bool
	err    error
}

// lay builds layout l on a bounded worker pool, updates state, and triggers redraws.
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
		// Release newly created reel if the layout slept or closed while building.
		if m.reel != nil {
			gone = append(gone, m.reel)
		}
	default:
		l.reel, l.blocks, l.marked, l.ready = m.reel, m.blocks, m.marked, true
		// Transmit Kitty cell frames immediately; rows already reference their IDs.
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

// release writes terminal delete sequences for reels.
func (t *Terminal) release(reels []*Reel) {
	var b strings.Builder
	for _, r := range reels {
		b.WriteString(r.Release())
	}
	t.write(b.String())
}

// tidyLocked evicts excess awake layouts to sleep and drops excess sleeping layouts.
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

// dropLocked removes layout l and returns its reel for release.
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

// build decodes, scales, and encodes a layout on a background worker.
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

// target computes scaled pixel dimensions for proto, aligning Sixel height to sixelBand.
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

// within downscales img to fit within w by h without upscaling.
func within(img *image.NRGBA, w, h int) *image.NRGBA {
	iw, ih := img.Rect.Dx(), img.Rect.Dy()
	if iw <= w && ih <= h {
		return img
	}
	f := math.Min(float64(w)/float64(iw), float64(h)/float64(ih))
	return resampled(img, max(int(math.Round(float64(iw)*f)), 1), max(int(math.Round(float64(ih)*f)), 1))
}

// canvas composites img onto a w by h RGBA buffer (transparent for Kitty, opaque surface-blended for Sixel/iTerm2).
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

// blocksOf renders img into mosaic block-glyph rows over surface.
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

// channels formats c as semicolon-separated RGB SGR parameters.
func channels(c color.RGBA) string {
	return strconv.Itoa(int(c.R)) + ";" + strconv.Itoa(int(c.G)) + ";" + strconv.Itoa(int(c.B))
}

// markedRows generates placeholder rows with 24-bit underline color marks encoding row and edge position.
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

// markOf extracts the 24-bit underline color mark from a marked cell.
func markOf(c *uv.Cell) (uint32, bool) {
	if c == nil || c.Style.UnderlineColor == nil || c.Style.Underline != uv.UnderlineNone || c.Width != 1 || c.Content != " " {
		return 0, false
	}
	r, g, b, _ := c.Style.UnderlineColor.RGBA()
	return r>>8<<16 | g>>8<<8 | b>>8, true
}

// Pictured reports whether c belongs to a Kitty image cell or a placed-image mark cell.
func Pictured(c *uv.Cell) bool {
	_, marked := markOf(c)
	return marked || ImageCell(c)
}

// idOf extracts the 24-bit Kitty image ID from a placeholder cell.
func idOf(c *uv.Cell) (uint32, bool) {
	if !ImageCell(c) || c.Style.Fg == nil {
		return 0, false
	}
	r, g, b, _ := c.Style.Fg.RGBA()
	return r>>8<<16 | g>>8<<8 | b>>8, true
}

// Spot describes a placed image's screen rectangle and visible regions.
type Spot struct {
	X, Y, Cols, Rows int
	// parts lists visible sub-rectangles in box coordinates, or nil when unclipped.
	parts []image.Rectangle
	l     *layout
	reel  *Reel
}

// Scene holds placed spots and Kitty cell layouts found in a composed frame.
type Scene struct {
	spots []Spot
	cells []*layout
}

// run is a contiguous horizontal span of marked cells belonging to one layout row.
type run struct {
	y, x0, x1, row int
	first, last    int
}

// runAt scans a contiguous run of cells from the same layout row starting at x.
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

// origin computes the screen X coordinate of the box's left edge from a run containing a first or last cell.
func (r run) origin(cols int) (int, bool) {
	switch {
	case r.first == markFirst:
		return r.x0, true
	case r.last == markLast:
		return r.x1 - cols, true
	}
	return 0, false
}

// fits reports whether run r aligns with a box starting at x0 of width cols.
func (r run) fits(x0, cols int) bool {
	c0, c1 := r.x0-x0, r.x1-x0
	return c0 >= 0 && c1 <= cols && c1 > c0 && kindAt(c0, cols) == r.first && kindAt(c1-1, cols) == r.last
}

// spotsOf groups runs into placed Spot boxes, discarding fragmented runs.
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

// parts coalesces visible cell runs into maximal rectangles, returning nil if the whole box is visible.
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

// spans reports whether line[c:end] is exclusively true.
func spans(line []bool, c, end int) bool {
	if c > 0 && line[c-1] || end < len(line) && line[end] {
		return false
	}
	return !slices.Contains(line[c:end], false)
}

// Scan inspects composed lines for marked cells and Kitty placeholders, waking sleeping layouts as needed.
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

// Pictures converts a scanned Scene into tty.Pictures placement and color-swap operations.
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

// cellColor converts the low 24 bits of a Kitty image ID into a tty.Color.
func cellColor(id uint32) tty.Color { return tty.RGB(uint8(id>>16), uint8(id>>8), uint8(id)) }

// Revision returns layout and frame change counters.
func (t *Terminal) Revision() (layouts, frames uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gallery.rev, t.gallery.turned
}

// Forget invalidates transmitted terminal images before leaving the alternate screen.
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

// Wipe returns the Kitty range-delete sequence for all icebath image IDs.
func (t *Terminal) Wipe() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.drawsLocked(KittyCells) && !t.drawsLocked(KittyPlaced) {
		return ""
	}
	return t.wipe
}

// Shed puts half or all awake layouts to sleep and releases their terminal images on memory pressure.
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

// Release deletes all terminal images on exit.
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
