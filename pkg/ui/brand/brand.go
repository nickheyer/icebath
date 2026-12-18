// Package brand renders the empty-session backdrop in terminal cells using the icebath banner art or user-configured images.
package brand

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/assets"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/pictures/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// Widest and Least bound banner width in cells.
	Widest = 160
	Least  = 72
	// Marked is the minimum banner width in cells for a large window.
	Marked = 112
	// logoWidest caps logo width in cells; markLeast is the minimum width for a legible wordmark.
	logoWidest = 80
	markLeast  = 56
	// stackLeast is the minimum row count for a legible stacked logo mark.
	stackLeast = (2*markLeast*markHeight + 2*markWidth - 1) / (2 * markWidth)
)

// Name is the fallback spaced text mark; Stroke is its divider glyph.
const (
	Name   = "i c e │ b a t h"
	Stroke = "│"
)

const (
	// artWidth and artHeight are the banner art dimensions in pixels; markWidth and markHeight are the cropped wordmark dimensions.
	artWidth, artHeight   = 2048, 768
	markWidth, markHeight = 1820, 288
	// Wordmark placement fractions relative to the banner.
	markLeft, markTop, markAcross = 0.04, 0.2, 0.5
	// nameTop is the vertical fraction for the text fallback name.
	nameTop = 0.4
	// trace is the minimum alpha threshold distinguishing wordmark pixels from surrounding haze.
	trace = 8
	// markDown caps logo height as a fraction of banner rows.
	markDown = 0.6
	// leastAcross and leastDown are minimum cell dimensions for user-configured images.
	leastAcross, leastDown = 8, 2
	// mostPixels caps user-configured image size in pixels.
	mostPixels = 64 << 20
	// mostBytes caps the size of a user-configured image file, four bytes for each pixel mostPixels allows.
	mostBytes = mostPixels * 4
	// headBytes is how much of an image file Probe reads for its header first.
	headBytes = 1 << 20
	// keep and keptDrawn control pixel cache TTL and drawn backdrop cache size.
	keep      = 20 * time.Second
	keptDrawn = 4
)

// Size classifies window backdrop dimensions into Large, Medium, or Small.
type Size int

const (
	Large Size = iota
	Medium
	Small
	sizes
)

// Sizes returns backdrop sizes from largest to smallest.
func Sizes() []Size { return []Size{Large, Medium, Small} }

// Room returns the minimum cell dimensions for s, or zeros for Small.
func (s Size) Room() (cols, rows int) {
	switch s {
	case Large:
		return Marked, Rows(Marked)
	case Medium:
		return Least, Rows(Least)
	}
	return 0, 0
}

// Slot identifies an art or logo backdrop slot for a given Size.
type Slot struct {
	Logo bool
	Size Size
}

// Own selects the built-in icebath graphic; None leaves the slot empty.
const (
	Own  = "icebath"
	None = ""
)

// Default returns the default value for slot (Own except Small art, which is None).
func Default(slot Slot) string {
	if !slot.Logo && slot.Size == Small {
		return None
	}
	return Own
}

// Letter and stroke colors for dark and light wordmarks.
var (
	paleLetters, paleStroke = color.RGBA{R: 0xd9, G: 0xe8, B: 0xee, A: 0xff}, color.RGBA{R: 0xf1, G: 0x03, B: 0x23, A: 0xff}
	darkLetters, darkStroke = color.RGBA{A: 0xff}, color.RGBA{R: 0x24, G: 0x61, B: 0x86, A: 0xff}
)

// pale reports whether surface has higher contrast with paleLetters than darkLetters.
func pale(surface color.Color) bool {
	return theme.Ratio(paleLetters, surface) >= theme.Ratio(darkLetters, surface)
}

// Inks returns the letter and stroke colors matching the wordmark for surface.
func Inks(surface color.Color) (letters, stroke color.RGBA) {
	if pale(surface) {
		return paleLetters, paleStroke
	}
	return darkLetters, darkStroke
}

// Rows returns the cell height for a banner cols cells wide.
func Rows(cols int) int {
	return int(math.Round(float64(cols) * artHeight / artWidth / 2))
}

// Fit returns the widest banner cell dimensions (between Least and Widest) fitting within cols by rows, or zeros.
func Fit(cols, rows int) (int, int) {
	across := min(cols, Widest)
	for across >= Least && Rows(across) > rows {
		across--
	}
	if across < Least {
		return 0, 0
	}
	return across, Rows(across)
}

// sources holds decoded built-in banner art and cropped wordmarks.
type sources struct {
	art   *image.NRGBA
	marks [2]*image.NRGBA
}

// pictureOf keys a decoded image by path and logo-cropping flag.
type pictureOf struct {
	path string
	logo bool
}

// stacked keys the embedded square logo asset in held.read.
var stacked = pictureOf{path: Own, logo: true}

// picture caches decoded dimensions, pixels, and any load error for a user image.
type picture struct {
	img  *image.NRGBA
	size image.Point
	err  error
}

// holding stores slot settings, cached decoded images, and update serials.
type holding struct {
	mu     sync.Mutex
	src    sources
	asked  uint64
	put    [2][sizes]string
	read   map[pictureOf]*picture
	serial uint64
}

// held starts every slot at its Default: the art slots show icebath except the Small one, and every logo slot shows it.
var held = &holding{put: [2][sizes]string{{Large: Own, Medium: Own, Small: None}, {Large: Own, Medium: Own, Small: Own}}}

// at returns array indices for s in held.put, clamping Size.
func (s Slot) at() (kind int, size Size) {
	if s.Logo {
		kind = 1
	}
	return kind, min(max(s.Size, Large), Small)
}

// Put assigns Own, None, or a file path to slot and invalidates cached images and backdrops.
func Put(slot Slot, picture string) {
	picture = strings.TrimSpace(picture)
	kind, size := slot.at()
	held.mu.Lock()
	was := held.put[kind][size]
	held.put[kind][size] = picture
	held.serial++
	for _, of := range []string{was, picture} {
		delete(held.read, pictureOf{path: of, logo: slot.Logo})
	}
	held.mu.Unlock()
	drawn.mu.Lock()
	drawn.order, drawn.cells = nil, nil
	drawn.mu.Unlock()
}

// Serial returns the Put revision counter for cache keys.
func Serial() uint64 {
	held.mu.Lock()
	defer held.mu.Unlock()
	return held.serial
}

// filed reports whether picture is a file path rather than Own or None.
func filed(picture string) bool { return picture != Own && picture != None }

// Check validates that the file configured for slot can be decoded; run off the UI loop.
func Check(slot Slot) error {
	kind, size := slot.at()
	held.mu.Lock()
	picture := held.put[kind][size]
	held.mu.Unlock()
	if !filed(picture) {
		return nil
	}
	_, err := custom(pictureOf{path: picture, logo: slot.Logo})
	return err
}

// Mark reports whether the logo slot for the window dimensions is set to Own.
func Mark(w, room int) bool {
	held.mu.Lock()
	defer held.mu.Unlock()
	return held.put[1][sizeOf(w, room)] == Own
}

// sizeOf returns the Size class for a window of w by room cells.
func sizeOf(w, room int) Size {
	switch across, _ := Fit(w, room); {
	case across >= Marked:
		return Large
	case across > 0:
		return Medium
	}
	return Small
}

// linger schedules pixel memory release after keep; caller must hold held.mu.
func linger() {
	held.asked++
	asked := held.asked
	time.AfterFunc(keep, func() {
		held.mu.Lock()
		defer held.mu.Unlock()
		if held.asked != asked {
			return
		}
		held.src = sources{}
		for _, pic := range held.read {
			pic.img = nil
		}
	})
}

// artwork returns the built-in art and optional surface-matched wordmark.
func artwork(surface color.Color, marked bool) (art, mark *image.NRGBA, err error) {
	held.mu.Lock()
	defer held.mu.Unlock()
	linger()
	if held.src.art == nil {
		if held.src.art, err = decode(assets.BannerArt); err != nil {
			return nil, nil, err
		}
	}
	if !marked {
		return held.src.art, nil, nil
	}
	which, data := 0, assets.BannerTextBlack
	if pale(surface) {
		which, data = 1, assets.BannerTextWhite
	}
	if held.src.marks[which] == nil {
		whole, err := decode(data)
		if err != nil {
			return nil, nil, err
		}
		held.src.marks[which] = cut(whole)
	}
	return held.src.art, held.src.marks[which], nil
}

// custom loads and caches a user image (or the embedded stacked mark), cropping logos to visible pixels.
func custom(of pictureOf) (*image.NRGBA, error) {
	held.mu.Lock()
	if pic := held.read[of]; pic != nil && (pic.err != nil || pic.img != nil) {
		linger()
		held.mu.Unlock()
		return pic.img, pic.err
	}
	serial := held.serial
	held.mu.Unlock()
	var img *image.NRGBA
	var err error
	if of == stacked {
		// Decode the embedded square logo and cache it like a user image.
		img, err = decode(assets.SquareLogo)
	} else {
		img, err = load(of.path)
	}
	if err == nil && of.logo {
		img = cut(img)
	}
	held.mu.Lock()
	defer held.mu.Unlock()
	// Cache only if Put did not modify slots during the load.
	if serial == held.serial {
		if held.read == nil {
			held.read = map[pictureOf]*picture{}
		}
		pic := &picture{img: img, err: err}
		if err == nil {
			pic.size = img.Bounds().Size()
		}
		held.read[of] = pic
		linger()
	}
	return img, err
}

// Probe validates image headers and pixel limits without decoding full pixel data. It reads only headBytes initially (expanding if
// the header requires more) so UI settings checks do not load entire large files.
func Probe(path string) error {
	_, err := checked(path, false)
	return err
}

// checked opens path, validates its image header and pixel limits through the guarded reader, and returns the bytes read (the full
// file when whole is true, or just enough bytes for the header). Non-regular files and files larger than mostBytes are rejected.
func checked(path string, whole bool) ([]byte, error) {
	expanded := fsx.ExpandHome(path)
	failed := func(err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("file not found: %s", path)
		}
		return fmt.Errorf("failed to read %s: %w", path, err)
	}
	// Stat before opening so a named pipe cannot block waiting for a writer, then verify the opened descriptor matches.
	info, err := os.Stat(expanded)
	if err != nil {
		return nil, failed(err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not an image file", path)
	}
	file, err := os.Open(expanded)
	if err != nil {
		return nil, failed(err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, failed(err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%s is not an image file", path)
	}
	if opened.Size() > mostBytes {
		return nil, fmt.Errorf("%s is too large (%d MB)", path, (opened.Size()+1<<20-1)>>20)
	}
	limit := int64(headBytes)
	if whole {
		limit = mostBytes
	}
	data := make([]byte, min(opened.Size(), limit))
	n, err := io.ReadFull(file, data)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, failed(err)
	}
	data = data[:n]
	_, width, height, err := pictures.Probe(data)
	if err != nil && !errors.Is(err, pictures.ErrFormat) && int64(len(data)) == limit && limit < mostBytes {
		// The header runs past the first headBytes: a TIFF directory, an icon payload, or a JPEG frame after large metadata.
		// A file with no recognized image header stays invalid no matter how much more is read.
		rest, readErr := io.ReadAll(io.LimitReader(file, mostBytes-limit))
		if readErr != nil {
			return nil, failed(readErr)
		}
		data = append(data, rest...)
		_, width, height, err = pictures.Probe(data)
	}
	switch {
	case errors.Is(err, pictures.ErrFormat):
		return nil, fmt.Errorf("%s is not a PNG, JPEG, GIF, WebP, BMP, TIFF, ICO, AVIF or HEIC image", path)
	case err != nil:
		return nil, fmt.Errorf("%s could not be read: %w", path, err)
	case width < 1 || height < 1 || int64(width)*int64(height) > mostPixels:
		return nil, fmt.Errorf("%s is too large (%dx%d pixels)", path, width, height)
	}
	return data, nil
}

// load decodes an image file as non-premultiplied NRGBA.
func load(path string) (*image.NRGBA, error) {
	data, err := checked(path, true)
	if err != nil {
		return nil, err
	}
	img, _, err := pictures.Read(data, mostPixels)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	return plain(img), nil
}

// decode decodes embedded image bytes as non-premultiplied NRGBA through the guarded pictures reader.
func decode(data []byte) (*image.NRGBA, error) {
	img, _, err := pictures.Read(data, mostPixels)
	if err != nil {
		return nil, err
	}
	return plain(img), nil
}

// plain converts img to NRGBA if not already that format.
func plain(img image.Image) *image.NRGBA {
	if plain, ok := img.(*image.NRGBA); ok {
		return plain
	}
	out := image.NewNRGBA(image.Rect(0, 0, img.Bounds().Dx(), img.Bounds().Dy()))
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	return out
}

// cut crops img to the bounding box of pixels with alpha above trace.
func cut(img *image.NRGBA) *image.NRGBA {
	b := img.Bounds()
	box := image.Rectangle{Min: b.Max, Max: b.Min}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		row := img.Pix[img.PixOffset(b.Min.X, y):]
		for x := range b.Dx() {
			if row[4*x+3] > trace {
				box.Min.X, box.Max.X = min(box.Min.X, b.Min.X+x), max(box.Max.X, b.Min.X+x+1)
				box.Min.Y, box.Max.Y = min(box.Min.Y, y), max(box.Max.Y, y+1)
			}
		}
	}
	if box.Empty() {
		return img
	}
	out := image.NewNRGBA(image.Rect(0, 0, box.Dx(), box.Dy()))
	draw.Draw(out, out.Bounds(), img, box.Min, draw.Src)
	return out
}

// plan describes the layout and asset selections for a rendered backdrop.
type plan struct {
	size       Size
	cols, rows int
	art        string
	ownArt     bool
	across     int
	logo       string
	ownMark    bool
	stack      bool
	mark       image.Rectangle
	named      bool
}

// banner reports whether the backdrop includes art positioned in the corner.
func (p plan) banner() bool { return p.art != "" }

// fit computes the largest cell dimensions fitting size within cols by rows, or zeros if too small.
func fit(size image.Point, cols, rows int) (int, int) {
	if size.X < 1 || size.Y < 1 || cols < 1 || rows < 1 {
		return 0, 0
	}
	down := func(across int) int {
		return max(int(math.Round(float64(across)*float64(size.Y)/float64(size.X)/2)), 1)
	}
	across := cols
	if down(across) > rows {
		across = min(cols, int(float64(rows)*2*float64(size.X)/float64(size.Y)))
		for across > 1 && down(across) > rows {
			across--
		}
	}
	if across < 1 || down(across) > rows {
		return 0, 0
	}
	return across, down(across)
}

// planFor computes the backdrop plan for w by room cells and returns any unread image keys; caller must hold held.mu.
func planFor(w, room int) (p plan, missing []pictureOf) {
	p.size = sizeOf(w, room)
	art, logo := held.put[0][p.size], held.put[1][p.size]
	// sized returns cached image dimensions, appending unread keys to missing.
	sized := func(of pictureOf) (image.Point, bool) {
		pic := held.read[of]
		if pic == nil {
			missing = append(missing, of)
			return image.Point{}, false
		}
		return pic.size, pic.err == nil
	}
	artSize, artReads := image.Pt(artWidth, artHeight), art == Own
	if filed(art) {
		artSize, artReads = sized(pictureOf{path: art})
	}
	var logoSize image.Point
	logoReads := false
	if filed(logo) {
		logoSize, logoReads = sized(pictureOf{path: logo, logo: true})
	}
	if len(missing) > 0 {
		return plan{}, missing
	}
	if artReads {
		if cols, rows := fit(artSize, min(w, Widest), room); cols >= leastAcross && rows >= leastDown {
			p.art, p.ownArt, p.across, p.cols, p.rows = art, art == Own, cols, cols, rows
		}
	}
	if logo == Own {
		logoSize, logoReads = image.Pt(markWidth, markHeight), true
	}
	if !logoReads {
		return p, nil
	}
	// Wordmark requires markLeast cells for legibility; custom logos require leastAcross.
	least := leastAcross
	if logo == Own {
		least = markLeast
	}
	var box image.Rectangle
	if p.banner() {
		box = onArt(logoSize, w, p.across, p.rows)
	} else if cols, rows := fit(logoSize, min(w, logoWidest), room); cols > 0 {
		box = image.Rect(0, 0, cols*mosaic.Sub, rows*mosaic.Sub)
	}
	switch {
	case box.Dx() >= least*mosaic.Sub:
		p.logo, p.ownMark, p.mark = logo, logo == Own, box
		if !p.banner() {
			p.cols, p.rows = box.Dx()/mosaic.Sub, box.Dy()/mosaic.Sub
		} else if box.Min.X < 0 {
			// Expand backdrop width leftwards when the logo extends beyond the art's left edge.
			out := (-box.Min.X + mosaic.Sub - 1) / mosaic.Sub
			p.cols, p.mark = p.cols+out, box.Add(image.Pt(out*mosaic.Sub, 0))
		}
	case logo == Own && !p.banner():
		// Without art or wordmark space, use the stacked logo if legible, otherwise fall back to text.
		size, reads := sized(stacked)
		if len(missing) > 0 {
			return plan{}, missing
		}
		cols, rows := fit(size, min(w, logoWidest), room)
		if !reads || rows < stackLeast {
			p.named = true
			break
		}
		p.logo, p.stack, p.cols, p.rows = logo, true, cols, rows
		p.mark = image.Rect(0, 0, cols*mosaic.Sub, rows*mosaic.Sub)
	case logo == Own:
		p.named = true
	}
	return p, nil
}

// onArt computes the logo sample rectangle positioned over the open left area of the banner art.
func onArt(logo image.Point, w, across, down int) image.Rectangle {
	wide, tall := across*mosaic.Sub, down*mosaic.Sub
	end := int(math.Round(float64(wide) * (markLeft + markAcross)))
	free := (w-across)*mosaic.Sub + end - int(math.Round(float64(wide)*markLeft))
	dx := min(logoWidest*mosaic.Sub, free)
	if dx < 1 {
		return image.Rectangle{}
	}
	dy := max(int(math.Round(float64(dx)*float64(logo.Y)/float64(logo.X)/2)), 1)
	if most := int(float64(tall) * markDown); dy > most && most > 0 {
		dx, dy = max(int(math.Round(float64(dx)*float64(most)/float64(dy))), 1), most
	}
	top := int(math.Round(float64(tall) * markTop))
	return image.Rect(end-dx, top, end, top+dy)
}

// Backdrop holds rendered mosaic cells, corner alignment, and text-only fallback state. Callers must not mutate Cells.
type Backdrop struct {
	Cells  [][]mosaic.Cell
	Corner bool
	Named  bool
}

// drawnFor is the cache key for rendered backdrops.
type drawnFor struct {
	serial     uint64
	size       Size
	cols, rows int
	across     int
	mark       image.Rectangle
	surface    color.RGBA
}

// drawn is an LRU-ordered cache of up to keptDrawn rendered backdrops.
var drawn struct {
	mu    sync.Mutex
	order []drawnFor
	cells map[drawnFor][][]mosaic.Cell
}

// opaque converts c to opaque RGBA.
func opaque(c color.Color) color.RGBA {
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 0xff}
}

// planned computes the backdrop plan and cache key, reporting whether all user images are already loaded.
func planned(w, room int, surface color.Color) (plan, drawnFor, bool) {
	held.mu.Lock()
	defer held.mu.Unlock()
	p, missing := planFor(w, room)
	key := drawnFor{serial: held.serial, size: p.size, cols: p.cols, rows: p.rows, across: p.across, mark: p.mark, surface: opaque(surface)}
	return p, key, len(missing) == 0
}

// Drawn returns a cached or text-only backdrop for w by room cells without blocking.
func Drawn(w, room int, surface color.Color) (Backdrop, bool) {
	p, key, told := planned(w, room, surface)
	switch {
	case !told:
		return Backdrop{}, false
	case p.cols == 0:
		return Backdrop{Named: p.named}, true
	}
	drawn.mu.Lock()
	defer drawn.mu.Unlock()
	cells, ok := drawn.cells[key]
	return Backdrop{Cells: cells, Corner: p.banner()}, ok
}

// Draw renders the backdrop for w by room cells over surface, loading and scaling images off the UI loop.
func Draw(w, room int, surface color.Color) (Backdrop, error) {
	for {
		if back, ok := Drawn(w, room, surface); ok {
			return back, nil
		}
		held.mu.Lock()
		_, missing := planFor(w, room)
		held.mu.Unlock()
		for _, of := range missing {
			custom(of)
		}
		p, key, told := planned(w, room, surface)
		if !told || p.cols == 0 {
			continue
		}
		cells, again, err := compose(p, key.surface)
		if err != nil {
			return Backdrop{}, err
		}
		// Retry planning if a previously readable file became unreadable.
		if again {
			continue
		}
		drawn.mu.Lock()
		if drawn.cells == nil {
			drawn.cells = map[drawnFor][][]mosaic.Cell{}
		}
		if _, ok := drawn.cells[key]; !ok {
			drawn.order = append(drawn.order, key)
		}
		drawn.cells[key] = cells
		for len(drawn.order) > keptDrawn {
			delete(drawn.cells, drawn.order[0])
			drawn.order = slices.Delete(drawn.order, 0, 1)
		}
		drawn.mu.Unlock()
		return Backdrop{Cells: cells, Corner: p.banner()}, nil
	}
}

// compose renders the cells for plan p over surface, returning again=true if a user image disappeared.
func compose(p plan, surface color.RGBA) (cells [][]mosaic.Cell, again bool, err error) {
	var art, mark *image.NRGBA
	if p.ownArt || p.ownMark {
		own, wordmark, err := artwork(surface, p.ownMark)
		if err != nil {
			return nil, false, err
		}
		if p.ownArt {
			art = own
		}
		mark = wordmark
	}
	if p.art != "" && !p.ownArt {
		if art, err = custom(pictureOf{path: p.art}); err != nil {
			return nil, true, nil
		}
	}
	if p.logo != "" && !p.ownMark {
		if mark, err = custom(pictureOf{path: p.logo, logo: true}); err != nil {
			return nil, true, nil
		}
		if p.stack {
			mark = stackedOn(mark, surface)
		}
	}
	// Align art to the right edge of the backdrop.
	left := p.cols - p.across
	canvas := mosaic.New(p.cols, p.rows)
	if art != nil {
		canvas.Draw(art, art.Bounds(), left*mosaic.Sub, 0, p.across*mosaic.Sub, p.rows*mosaic.Sub)
	}
	if mark != nil {
		canvas.Draw(mark, mark.Bounds(), p.mark.Min.X, p.mark.Min.Y, p.mark.Dx(), p.mark.Dy())
	}
	cells = canvas.Cells(surface)
	if p.named {
		x, y := left+int(math.Round(float64(p.across)*markLeft))+1, int(math.Round(float64(p.rows)*nameTop))
		write(cells, x, y, surface, !p.ownArt)
	}
	return cells, false, nil
}

// stackedOn recolors the stacked logo for surface with solid opaque pixels so dark letters do not tint gray.
func stackedOn(mark *image.NRGBA, surface color.Color) *image.NRGBA {
	letters, stroke := Inks(surface)
	out := image.NewNRGBA(mark.Bounds())
	for y := range mark.Bounds().Dy() {
		from, to := mark.Pix[y*mark.Stride:], out.Pix[y*out.Stride:]
		for x := 0; x < 4*mark.Bounds().Dx(); x += 4 {
			if from[x+3] < 0x80 {
				continue
			}
			ink := letters
			if r, g, b := int(from[x]), int(from[x+1]), int(from[x+2]); r > g+64 && r > b+64 {
				ink = stroke
			}
			to[x], to[x+1], to[x+2], to[x+3] = ink.R, ink.G, ink.B, 0xff
		}
	}
	return out
}

// nameForms lists fallback text name variants from widest to compact.
var nameForms = []string{Name, "ice" + Stroke + "bath"}

// write renders the fallback text name into row y at x when it fits, masking underlying blocks if over is true.
func write(cells [][]mosaic.Cell, x, y int, surface color.RGBA, over bool) {
	if y < 0 || y >= len(cells) || x < 0 {
		return
	}
	letters, stroke := Inks(surface)
	var name []rune
	for _, form := range nameForms {
		if runes := []rune(form); x+len(runes) <= len(cells[y]) {
			name = runes
			break
		}
	}
	if name == nil {
		return
	}
	// Clear block glyphs around the text so letters do not collide with mosaic blocks.
	for i := -1; i <= len(name); i++ {
		at := x + i
		if at < 0 || at >= len(cells[y]) {
			continue
		}
		was := cells[y][at]
		if i < 0 || i == len(name) || name[i] == ' ' {
			if over && !was.Clear() {
				cells[y][at] = mosaic.Cell{Glyph: " ", Bg: ground(was)}
			}
			continue
		}
		if !was.Clear() && !over {
			continue
		}
		ink := letters
		if string(name[i]) == Stroke {
			ink = stroke
		}
		cells[y][at] = mosaic.Cell{Glyph: string(name[i]), Fg: ink, Bg: ground(was)}
	}
}

// ground computes the background color for a text character over a mosaic cell.
func ground(cell mosaic.Cell) color.RGBA {
	switch {
	case cell.Fg.A == 0:
		return cell.Bg
	case cell.Bg.A == 0:
		return cell.Fg
	}
	mid := func(a, b uint8) uint8 { return uint8((int(a) + int(b) + 1) / 2) }
	return color.RGBA{R: mid(cell.Fg.R, cell.Bg.R), G: mid(cell.Fg.G, cell.Bg.G), B: mid(cell.Fg.B, cell.Bg.B), A: 0xff}
}
