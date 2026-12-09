// Package brand draws the new session backdrop in terminal cells: the icebath banner from the README art, which shows the bather in the
// tub with the wordmark in the open space over the left end of the tub, or the pictures that the user sets in place of the art and the logo
package brand

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io/fs"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	_ "golang.org/x/image/webp"

	"github.com/nickheyer/icebath/v2/assets"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// Widest and Least are the maximum and minimum banner widths in cells. Below Least, the bather is no longer recognizable
	Widest = 160
	Least  = 72
	// Marked is the banner width in cells from which a window counts as large
	Marked = 112
	// logoWidest is the maximum logo width in cells, and markLeast is the width the wordmark needs so its thin letters stay readable. With
	// less room, the stacked mark is drawn where it is readable, and otherwise the name is written in text
	logoWidest = 80
	markLeast  = 56
	// stackLeast is the number of rows the stacked mark needs so its two lines of letters stay readable. Each line is then as tall as the
	// wordmark at its minimum width, markLeast
	stackLeast = (2*markLeast*markHeight + 2*markWidth - 1) / (2 * markWidth)
)

// Name is the icebath name in text for places where the wordmark can't be drawn, with its letters spaced the way the wordmark spaces them.
// Stroke is the bar inside the name
const (
	Name   = "i c e │ b a t h"
	Stroke = "│"
)

const (
	// artWidth and artHeight are the art size in pixels, which the banner cells follow. markWidth and markHeight are the wordmark size in
	// pixels after the cut to its letters, which sets the room a wordmark needs
	artWidth, artHeight   = 2048, 768
	markWidth, markHeight = 1820, 288
	// The wordmark position in the banner, as a fraction of the banner size: its left edge, its top, and how far across it reaches
	markLeft, markTop, markAcross = 0.04, 0.2, 0.5
	// nameTop is how far down the banner the name in text is written, as a fraction of the banner height. That row is level with the
	// middle of the wordmark that the name replaces, and the name starts one cell in from the wordmark left edge
	nameTop = 0.4
	// trace is the pixel alpha, out of 255, above which a pixel counts as part of a wordmark rather than the haze around it
	trace = 8
	// markDown is the maximum share of banner rows that a logo may take, measured down from the logo top. A picture in place of the
	// wordmark that is taller for its width than the wordmark is drawn smaller until it fits within the banner
	markDown = 0.6
	// leastAcross and leastDown are the minimum size in cells for drawing a picture that the user sets
	leastAcross, leastDown = 8, 2
	// mostPixels is the maximum pixel count for a picture that the user sets, because each pixel takes four bytes while the picture is drawn
	mostPixels = 64 << 20
	// How long the pictures read from their files are kept after the last backdrop drawn from them, and how many backdrops are kept
	keep      = 20 * time.Second
	keptDrawn = 4
)

// Size is the size class of a backdrop, set by the room that a window has for it. Each size has its own art and logo
type Size int

const (
	Large Size = iota
	Medium
	Small
	sizes
)

// The sizes, largest first
func Sizes() []Size { return []Size{Large, Medium, Small} }

// Room returns the minimum window room for the size, in cells across and rows. Small has no minimum, so Room returns zeros for Small
func (s Size) Room() (cols, rows int) {
	switch s {
	case Large:
		return Marked, Rows(Marked)
	case Medium:
		return Least, Rows(Least)
	}
	return 0, 0
}

// Slot identifies one backdrop picture: the art or the logo for a size
type Slot struct {
	Logo bool
	Size Size
}

// Own and None are the backdrop picture values that are not file paths. Own selects the icebath picture, and None leaves the slot blank
const (
	Own  = "icebath"
	None = ""
)

// Default returns the backdrop picture for a slot until the user puts another picture there: the icebath logo at every size, and the
// icebath art at every size except Small, where the art is not readable
func Default(slot Slot) string {
	if !slot.Logo && slot.Size == Small {
		return None
	}
	return Own
}

// The letter and stroke inks for the two wordmarks: the pale wordmark for dark surfaces and the dark wordmark for light surfaces
var (
	paleLetters, paleStroke = color.RGBA{R: 0xd9, G: 0xe8, B: 0xee, A: 0xff}, color.RGBA{R: 0xf1, G: 0x03, B: 0x23, A: 0xff}
	darkLetters, darkStroke = color.RGBA{A: 0xff}, color.RGBA{R: 0x24, G: 0x61, B: 0x86, A: 0xff}
)

// Reports whether a surface takes the pale wordmark for dark backgrounds, because its letters contrast with the surface at least as much
// as the dark wordmark letters
func pale(surface color.Color) bool {
	return theme.Ratio(paleLetters, surface) >= theme.Ratio(darkLetters, surface)
}

// Inks returns the letter and stroke inks for writing the name on a surface, which match the wordmark that the surface takes
func Inks(surface color.Color) (letters, stroke color.RGBA) {
	if pale(surface) {
		return paleLetters, paleStroke
	}
	return darkLetters, darkStroke
}

// Rows returns the row count for a banner cols cells across, because a cell is twice as tall as it is wide
func Rows(cols int) int {
	return int(math.Round(float64(cols) * artHeight / artWidth / 2))
}

// Fit returns the width and height in cells for the widest banner, from Least to Widest cells across, that fits in cols by rows cells, or
// zeros when no banner fits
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

// sources is the decoded icebath art and the two wordmarks cut to their letters. Each picture is decoded the first time a banner needs it
type sources struct {
	art   *image.NRGBA
	marks [2]*image.NRGBA
}

// pictureOf identifies a picture by its file path. logo marks a picture that is cut to its visible pixels, the way every logo is cut
type pictureOf struct {
	path string
	logo bool
}

// stacked is the key for the icebath stacked mark among the read pictures. Its path is Own, which no picture file uses, because a slot set
// to Own is never read from a file
var stacked = pictureOf{path: Own, logo: true}

// picture keeps the result from reading a picture file that the user set. img has the pixels while backdrops are drawn from them, size
// keeps the width and height after the pixels are released, and err explains why the file could not be read
type picture struct {
	img  *image.NRGBA
	size image.Point
	err  error
}

// holding keeps the pictures and the picture choices that every backdrop draw uses. The decoded pictures stay in memory while backdrops
// are drawn from them and are released a while after the last draw, because they take several megabytes. asked counts the requests for
// the pictures, so a pending release can detect that a newer request superseded it. put has the picture value for each slot by kind, art
// then logo, and by size. serial counts the changes to put, so a backdrop drawn from older pictures no longer matches its cache key
type holding struct {
	mu     sync.Mutex
	src    sources
	asked  uint64
	put    [2][sizes]string
	read   map[pictureOf]*picture
	serial uint64
}

var held = func() *holding {
	h := &holding{}
	for _, size := range Sizes() {
		h.put[0][size], h.put[1][size] = Default(Slot{Size: size}), Default(Slot{Logo: true, Size: size})
	}
	return h
}()

// at returns the kind and size indexes for a slot in put, with the size clamped to the known sizes
func (s Slot) at() (kind int, size Size) {
	if s.Logo {
		kind = 1
	}
	return kind, min(max(s.Size, Large), Small)
}

// Put sets the backdrop picture for a slot to Own, None or a picture file path. Every later backdrop uses the new pictures: Put drops the
// cached backdrops and forgets the read pictures for the old and new values, so a file is read again even when its path is unchanged, and
// a picture edited in its file shows after it is put again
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

// Serial returns how many times a backdrop picture was put. A caller that caches a backdrop uses this count in the cache key
func Serial() uint64 {
	held.mu.Lock()
	defer held.mu.Unlock()
	return held.serial
}

// filed reports whether a backdrop picture value is a file path rather than Own or None
func filed(picture string) bool { return picture != Own && picture != None }

// Check returns why the picture file for a slot can't be drawn, or nil when it can be drawn or the slot is not set to a file. It reads the
// file, so callers run it off the UI loop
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

// Mark reports whether the logo slot for a window w cells across with room rows for a backdrop is set to Own. A look without the colors to
// draw pictures writes the icebath name in text in that case
func Mark(w, room int) bool {
	held.mu.Lock()
	defer held.mu.Unlock()
	return held.put[1][sizeOf(w, room)] == Own
}

// sizeOf returns the backdrop size for a window w cells across with room rows for a backdrop
func sizeOf(w, room int) Size {
	switch across, _ := Fit(w, room); {
	case across >= Marked:
		return Large
	case across > 0:
		return Medium
	}
	return Small
}

// linger keeps the pictures for another keep period, then releases their pixels unless they were requested again. The caller locks
// held.mu first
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

// pictures returns the icebath art and, when marked is set, the wordmark that the surface takes
func pictures(surface color.Color, marked bool) (art, mark *image.NRGBA, err error) {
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

// custom returns the picture from a PNG, JPEG, GIF or WebP file, and reads the file only when its pixels are not in memory. A logo is cut
// to its visible pixels. The picture size, or the reason the file can't be read, is kept until the picture is put again. It reads the
// file, so callers run it off the UI loop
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
		// The icebath stacked mark is decoded from the embedded assets, like the other icebath pictures, and cached like a file picture
		img, err = decode(assets.SquareLogo)
	} else {
		img, err = load(of.path)
	}
	if err == nil && of.logo {
		img = cut(img)
	}
	held.mu.Lock()
	defer held.mu.Unlock()
	// The result is cached only when no Put changed the pictures during the read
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

// Probe returns why a file can't be drawn as a backdrop picture, judged from its first bytes, or nil when the file can be drawn
func Probe(path string) error {
	file, err := opened(path)
	if err == nil {
		file.Close()
	}
	return err
}

// opened opens a picture file and returns it at its start after its first bytes show a PNG, JPEG, GIF or WebP picture within the pixel
// limit
func opened(path string) (*os.File, error) {
	file, err := os.Open(fsx.ExpandHome(path))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("there is no file %s", path)
		}
		return nil, fmt.Errorf("%s can't be read: %w", path, err)
	}
	about, _, err := image.DecodeConfig(file)
	switch {
	case err != nil:
		err = fmt.Errorf("%s is not a PNG, JPEG, GIF or WebP picture", path)
	case about.Width < 1 || about.Height < 1 || about.Width*about.Height > mostPixels:
		err = fmt.Errorf("%s is too large at %d by %d pixels", path, about.Width, about.Height)
	default:
		if _, err = file.Seek(0, 0); err != nil {
			err = fmt.Errorf("%s can't be read: %w", path, err)
		}
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// load decodes a picture file into non-premultiplied RGBA, which keeps the alpha for each pixel apart from its color
func load(path string) (*image.NRGBA, error) {
	file, err := opened(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	img, _, err := image.Decode(file)
	if err != nil {
		return nil, fmt.Errorf("%s can't be read: %w", path, err)
	}
	return plain(img), nil
}

// decode decodes embedded PNG data into non-premultiplied RGBA
func decode(data []byte) (*image.NRGBA, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return plain(img), nil
}

// plain returns img as non-premultiplied RGBA, or img itself when it already has that form
func plain(img image.Image) *image.NRGBA {
	if plain, ok := img.(*image.NRGBA); ok {
		return plain
	}
	out := image.NewNRGBA(image.Rect(0, 0, img.Bounds().Dx(), img.Bounds().Dy()))
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	return out
}

// cut returns a new picture cropped to the box around every pixel with an alpha above trace, or img unchanged when it has no such pixel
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

// plan describes what a backdrop shows in the room a window has for it, worked out from the picture sizes in pixels. size is the backdrop
// size class, and cols and rows are the backdrop size in cells, or zero when the backdrop has no picture. The art, from icebath or a file,
// sits at the right edge over every row and is across cells wide. The logo is a file, the icebath wordmark, or the icebath stacked mark
// when there is no art and no room for the wordmark. mark is the logo box in samples. named reports whether the icebath name is written in
// text, into the art, or on its own when there is no art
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

// banner reports whether the backdrop has art, which goes into the window corner. A logo without art is centered in the window
func (p plan) banner() bool { return p.art != "" }

// fit returns the width and height in cells for the largest drawing of a picture size.X by size.Y pixels that fits in cols by rows cells,
// with a cell twice as tall as it is wide. It returns zeros when the box is too short for the picture at any width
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

// planFor works out the backdrop plan for a window w cells across with room rows for it, and lists the picture files that must be read
// before the plan is complete. The art is drawn at the maximum size that fits the room. The logo is also drawn at the maximum size that
// fits the window room, regardless of the art size, and sits on the art or centered in the window when there is no art. The icebath logo
// is its wordmark wherever the wordmark has room to stay readable. Otherwise it is the stacked mark when there is no art and the stacked
// mark is readable, and the name in text in every other case. A file that can't be read shows nothing. The caller locks held.mu first
func planFor(w, room int) (p plan, missing []pictureOf) {
	p.size = sizeOf(w, room)
	art, logo := held.put[0][p.size], held.put[1][p.size]
	// sized returns the pixel size of a picture file. It returns false when the file is still unread or can't be read, and it adds an unread
	// file to missing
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
	// The wordmark needs markLeast cells so its letters stay readable, and the name in text replaces it with less room. A file logo needs
	// only leastAcross cells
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
			// The logo extends past the left edge of the art into the free window room, and the backdrop widens to include the logo
			out := (-box.Min.X + mosaic.Sub - 1) / mosaic.Sub
			p.cols, p.mark = p.cols+out, box.Add(image.Pt(out*mosaic.Sub, 0))
		}
	case logo == Own && !p.banner():
		// With no room for the wordmark and no art under it, the logo is the icebath stacked mark, ice over bath, at the maximum size that
		// fits the room when its letters stay readable, and otherwise the name in text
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

// onArt returns the logo box in samples for a logo logo.X by logo.Y pixels on art across cells wide and down cells tall, in a window w
// cells across with the art at its right edge. The box is measured from the left edge of the art, and the logo may extend past that edge
// to the left. The logo ends where the open space in the icebath art ends, at the left end of the tub. From there it takes the free room,
// up to logoWidest cells wide, and the window room on the left side of the art counts the same as the open space in the art. A logo that
// would reach further down the art than markDown allows is drawn smaller. In a window exactly as wide as the art, the logo sits where the
// wordmark sits in the icebath banner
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

// Backdrop is a drawn backdrop. Cells has its rows of cells, or nil when the backdrop has no picture. Corner reports whether it goes into
// the bottom right corner of the window, which a backdrop with art does, rather than into the middle. Named reports whether the backdrop
// is only the icebath name in text, which happens when the icebath logo has no art under it and no room for a mark. The cells are shared
// with every caller that asks for the same backdrop, so callers must not change them
type Backdrop struct {
	Cells  [][]mosaic.Cell
	Corner bool
	Named  bool
}

// drawnFor is the cache key for a drawn backdrop: the Put serial, the size class, the cells across and down, the art width in cells, the
// logo box, and the surface color
type drawnFor struct {
	serial     uint64
	size       Size
	cols, rows int
	across     int
	mark       image.Rectangle
	surface    color.RGBA
}

// drawn caches the last keptDrawn backdrops, oldest first, because a window redrawn at the same size asks for the same backdrop again
var drawn struct {
	mu    sync.Mutex
	order []drawnFor
	cells map[drawnFor][][]mosaic.Cell
}

// opaque returns c as a fully opaque RGB color
func opaque(c color.Color) color.RGBA {
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 0xff}
}

// planned returns the backdrop plan for a window w cells across with room rows for it, the cache key for that plan over the surface color,
// and whether the plan is complete. The plan is incomplete while a picture file from the user is still unread
func planned(w, room int, surface color.Color) (plan, drawnFor, bool) {
	held.mu.Lock()
	defer held.mu.Unlock()
	p, missing := planFor(w, room)
	key := drawnFor{serial: held.serial, size: p.size, cols: p.cols, rows: p.rows, across: p.across, mark: p.mark, surface: opaque(surface)}
	return p, key, len(missing) == 0
}

// Drawn returns the backdrop for a window w cells across with room rows for it over the surface color, when that backdrop is still cached
// from an earlier draw or has no picture at all. It costs only a lookup, so the UI loop may call it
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

// Draw draws the backdrop for a window w cells across with room rows for it over the surface color: the art for its size class at the
// maximum size that fits the room, and the logo at the maximum size that fits the window, at the left end of the tub in the icebath art,
// or centered when there is no art. It reads and scales the pictures, so callers run it off the UI loop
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
		// A picture file that was readable before and is unreadable now makes compose fail, so the loop plans the backdrop again without
		// that picture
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

// compose draws the cells for a backdrop plan over the surface. It reports again when a picture file that the user set was readable
// before but cannot be read now, so the caller must plan the backdrop again
func compose(p plan, surface color.RGBA) (cells [][]mosaic.Cell, again bool, err error) {
	var art, mark *image.NRGBA
	if p.ownArt || p.ownMark {
		own, wordmark, err := pictures(surface, p.ownMark)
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
	// The art sits at the right edge of the backdrop, which is wider than the art when the logo extends past the art left edge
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

// stackedOn recolors the stacked mark with the letter and stroke inks for the wordmark that the surface takes, which the wordmark and the
// name in text also use on that surface. A red pixel, like the stroke and the dot on the i, takes the stroke ink, and every other pixel
// takes the letter ink. The mark is drawn as solid letters and a solid stroke: a pixel with half cover or more is fully opaque, and a
// pixel below half is clear. So no surface shows through a nearly solid letter in the file, which would turn black letters grey on a light
// surface, and no faint pixel around the letters covers a cell outside the mark. Each cell sample averages several mark pixels at any
// drawn size, so the edges stay smooth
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

// nameForms are the name's whole forms, longest first: its letters set apart the way the wordmark sets them, then close together.
var nameForms = []string{Name, "ice" + Stroke + "bath"}

// write writes the name into row y from column x in the surface inks, over cells without art. It uses the longest name form that fits in
// full from x, and writes nothing in a row too narrow for every form. With over set, such as on a picture that the user set, which may
// fill every cell, it also writes over art cells with each letter on the cell color, and the blanks between the letters and one cell
// before and after the name keep only the picture color.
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
	// Blanks over a picture drop its block marks, so no letter sits beside a picture block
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

// ground returns one background color for a letter on a picture cell: the midpoint between the foreground and background colors when the
// cell has both, and otherwise the single color that the cell has, or the zero color when it has neither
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
