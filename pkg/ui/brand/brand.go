// Package brand draws the backdrop of a new session in terminal cells: the icebath banner from the art the README shows, the bather in the
// tub with the wordmark in the open space over the left end of the tub, or the pictures a person put in place of the art and the logo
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
	// Cells across the banner at most and at least: any narrower, and the bather no longer reads
	Widest = 160
	Least  = 72
	// Cells across a banner of icebath's own from which a window counts as a large one
	Marked = 112
	// Cells across a logo is drawn at most, and those the wordmark needs for its thin letters to read: with less room than that the
	// stacked mark is drawn where it reads, otherwise the name is written in text
	logoWidest = 80
	markLeast  = 56
	// Rows the stacked mark needs for its two lines of letters to read, each as tall as the wordmark's are at the least it is drawn at
	stackLeast = (2*markLeast*markHeight + 2*markWidth - 1) / (2 * markWidth)
)

// The name as it is written where the wordmark can't be drawn, its letters set apart the way the wordmark sets them, and the stroke in it
const (
	Name   = "i c e │ b a t h"
	Stroke = "│"
)

const (
	// Pixels across and down the art, which the cells of a banner follow, and across and down a wordmark cut to its letters, which the
	// room for one is told by
	artWidth, artHeight   = 2048, 768
	markWidth, markHeight = 1820, 288
	// Where the wordmark stands in the banner, in shares of it: its left edge, its top, and how far across it reaches
	markLeft, markTop, markAcross = 0.04, 0.2, 0.5
	// How far down the banner the name is written, level with the middle of the wordmark it stands in for, a cell in from its left edge
	nameTop = 0.4
	// Cover of a pixel, of 255, from which it counts as part of a wordmark rather than the haze around it
	trace = 8
	// Share of the rows of a banner a logo may take at most, from where it stands down: a picture put in place of the wordmark that is
	// taller for its width than the wordmark is drawn smaller until it stands within the banner
	markDown = 0.6
	// Cells across and down a picture of a user's own needs to be drawn at all
	leastAcross, leastDown = 8, 2
	// Pixels a picture of a user's own may hold at most, as each takes four bytes while it is drawn from
	mostPixels = 64 << 20
	// How long the pictures read from their files are kept after the last backdrop drawn from them, and how many backdrops are kept
	keep      = 20 * time.Second
	keptDrawn = 4
)

// Size a backdrop is drawn at, by the room a window has for it. Each size has an art and a logo of its own
type Size int

const (
	Large Size = iota
	Medium
	Small
	sizes
)

// The sizes, largest first
func Sizes() []Size { return []Size{Large, Medium, Small} }

// Cells across and rows a window has room for at the least when it is of the size, none for the smallest
func (s Size) Room() (cols, rows int) {
	switch s {
	case Large:
		return Marked, Rows(Marked)
	case Medium:
		return Least, Rows(Least)
	}
	return 0, 0
}

// One picture of the backdrop: the art or the logo of a size
type Slot struct {
	Logo bool
	Size Size
}

// What a picture of the backdrop is, when it is not the file of a picture: icebath's, or none at all
const (
	Own  = "icebath"
	None = ""
)

// What a picture of the backdrop is until another is put: icebath's logo at every size, and its art at every size it reads at
func Default(slot Slot) string {
	if !slot.Logo && slot.Size == Small {
		return None
	}
	return Own
}

// Inks of the two wordmarks, letters then stroke: the one for dark surfaces and the one for light surfaces
var (
	paleLetters, paleStroke = color.RGBA{R: 0xd9, G: 0xe8, B: 0xee, A: 0xff}, color.RGBA{R: 0xf1, G: 0x03, B: 0x23, A: 0xff}
	darkLetters, darkStroke = color.RGBA{A: 0xff}, color.RGBA{R: 0x24, G: 0x61, B: 0x86, A: 0xff}
)

// Reports whether a surface takes the wordmark for dark backgrounds, the one whose letters stand out more against it
func pale(surface color.Color) bool {
	return theme.Ratio(paleLetters, surface) >= theme.Ratio(darkLetters, surface)
}

// Inks the name is written in on a surface, those of the wordmark the surface takes: its letters and its stroke
func Inks(surface color.Color) (letters, stroke color.RGBA) {
	if pale(surface) {
		return paleLetters, paleStroke
	}
	return darkLetters, darkStroke
}

// Rows of a banner that many cells across, a cell being twice as tall as it is wide
func Rows(cols int) int {
	return int(math.Round(float64(cols) * artHeight / artWidth / 2))
}

// Cells across and down of the widest banner a box of cells holds, none for a box that holds none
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

// The pictures of icebath's own as read from their files, the wordmarks cut to their letters, each read the first time a banner needs it
type sources struct {
	art   *image.NRGBA
	marks [2]*image.NRGBA
}

// A picture of a user's own by its file, and whether it is cut to what it holds as a logo is
type pictureOf struct {
	path string
	logo bool
}

// icebath's stacked mark among the pictures read: no file is named so, as a slot that is icebath's own is never read from a file
var stacked = pictureOf{path: Own, logo: true}

// A picture of a user's own as last read: its pixels while backdrops are drawn from it, how many it is across and down, kept after
// its pixels are let go, and why it could not be read when it could not
type picture struct {
	img  *image.NRGBA
	size image.Point
	err  error
}

// What the backdrops are drawn from. The pictures are held while backdrops are drawn from them and let go a while after the last one, as
// they take several megabytes. Asked counts the times they were asked for, by which a wait to let them go knows it was overtaken. Put
// holds what each picture of the backdrop is, the art then the logo, by size, and serial counts the times any of them changed, by which a
// backdrop drawn before is known to be of other pictures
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

// Place of a slot among the pictures put
func (s Slot) at() (kind int, size Size) {
	if s.Logo {
		kind = 1
	}
	return kind, min(max(s.Size, Large), Small)
}

// Makes a picture of the backdrop icebath's own, none, or the picture of a file. Every backdrop is drawn from the pictures as they are
// then: what was drawn before is let go of, and a file is read again even when it is the one named before, so a picture changed in its
// file shows once it is put again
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

// Count of the times a picture of the backdrop was put, which whoever keeps a backdrop keeps it by
func Serial() uint64 {
	held.mu.Lock()
	defer held.mu.Unlock()
	return held.serial
}

// Whether a picture of the backdrop is the file of a picture, rather than icebath's own or none
func filed(picture string) bool { return picture != Own && picture != None }

// Why the file a picture of the backdrop is can't be drawn, nil when it can or the picture is no file. It reads the file, so it is
// asked off the UI loop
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

// Whether the logo of a window that many cells across with that many rows for a backdrop is icebath's own, which a look with no colors
// to draw pictures in writes as the name
func Mark(w, room int) bool {
	held.mu.Lock()
	defer held.mu.Unlock()
	return held.put[1][sizeOf(w, room)] == Own
}

// Size of a window that many cells across with that many rows for a backdrop
func sizeOf(w, room int) Size {
	switch across, _ := Fit(w, room); {
	case across >= Marked:
		return Large
	case across > 0:
		return Medium
	}
	return Small
}

// Keeps the pictures a while longer from now, then lets their pixels go unless they were asked for again. Asked with the pictures held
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

// The art of icebath's own, and the wordmark a surface takes when one is wanted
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

// The picture of a file, read from it unless its pixels are held: a PNG, JPEG, GIF or WebP file, a logo cut to what it
// holds. What it is across and down, or why it can't be read, is kept until the picture is put again. It reads the file, so it is asked
// off the UI loop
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
		// icebath's stacked mark is read from the program itself, as its other pictures are, and kept as a file's picture is
		img, err = decode(assets.SquareLogo)
	} else {
		img, err = load(of.path)
	}
	if err == nil && of.logo {
		img = cut(img)
	}
	held.mu.Lock()
	defer held.mu.Unlock()
	// A picture put again while this one was read is read for itself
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

// Why a file can't be drawn as a picture of the backdrop, nil when it can, as far as its first bytes tell
func Probe(path string) error {
	file, err := opened(path)
	if err == nil {
		file.Close()
	}
	return err
}

// The file of a picture, open at its start, once its first bytes say it is a picture icebath draws from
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

// Picture of a file, the cover of each pixel kept apart from its color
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

// Picture of a PNG file with the cover of each pixel kept apart from its color
func decode(data []byte) (*image.NRGBA, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return plain(img), nil
}

// A picture with the cover of each pixel kept apart from its color, itself when it is kept so already
func plain(img image.Image) *image.NRGBA {
	if plain, ok := img.(*image.NRGBA); ok {
		return plain
	}
	out := image.NewNRGBA(image.Rect(0, 0, img.Bounds().Dx(), img.Bounds().Dy()))
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	return out
}

// The part of a picture that holds anything, as a picture of its own, the whole of one that holds nothing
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

// What a backdrop shows in the room a window has for it, worked out from how many pixels its pictures are across and down: the size it
// is drawn at and the cells across and down it takes, none when it holds no picture. The art, icebath's own or a file, stands at its
// right over all its rows, that many cells across. The logo is a file, icebath's wordmark or, alone where the wordmark has no room, its
// stacked mark, in the samples of the backdrop told, or icebath's name in text, written into the art or, with no art, alone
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

// Whether the backdrop holds art, which goes into the corner of the window. A logo alone stands in its middle
func (p plan) banner() bool { return p.art != "" }

// Cells across and down of the largest drawing of a picture that many pixels across and down that a box of cells holds, a cell being
// twice as tall as it is wide. None for a box too low for the picture at any width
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

// What the backdrop shows in a window that many cells across with that many rows for it, and the files that are to be read before it
// can be told. The art is drawn as large as the room allows, and so is the logo, by the room the window has and not by the art: it
// stands at the art, or alone where there is none. icebath's own logo is its wordmark wherever that has room to read, alone its stacked
// mark where that reads and the wordmark does not, and its name in text where neither does. A file that can't be read shows nothing.
// Asked with the pictures held
func planFor(w, room int) (p plan, missing []pictureOf) {
	p.size = sizeOf(w, room)
	art, logo := held.put[0][p.size], held.put[1][p.size]
	// How many pixels the picture of a file is across and down, false for one still to be read or one that can't be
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
	// The wordmark needs room for its letters to read, and is the name in text without it. A file is drawn however small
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
			// The logo reaches out of the art into the room the window has left of it, and the backdrop with it
			out := (-box.Min.X + mosaic.Sub - 1) / mosaic.Sub
			p.cols, p.mark = p.cols+out, box.Add(image.Pt(out*mosaic.Sub, 0))
		}
	case logo == Own && !p.banner():
		// With no room for the wordmark and no art under it, icebath's stacked mark, ice over bath, as large as the room allows where its
		// letters read, otherwise the name in text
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

// Samples a logo that many pixels across and down takes on art that many cells across and down, in a window that many cells across
// with the art at its right, from the left edge of the art, which the logo may reach out of to the left. The logo ends where the open
// space of icebath's art ends, at the left end of the tub, and from there is as wide as the window has room for and a logo is drawn at
// most, the room the window has left of the art counting as the art's own does. One that would reach further down the art than a logo
// may is drawn smaller. In a window just as wide as the art it stands where the wordmark stands in icebath's banner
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

// A backdrop as drawn: its rows of cells, none where it holds no picture, whether it goes into the bottom right corner of the window, as
// one with art does, rather than into its middle, and whether icebath's name stands alone in text, as its logo does with no art to stand
// on. The cells are shared with whoever asks for the same backdrop, and are not to be changed
type Backdrop struct {
	Cells  [][]mosaic.Cell
	Corner bool
	Named  bool
}

// What a backdrop was drawn for: the pictures as they were put, the size, the cells across and down, those across its art, where its
// logo stands, and the surface it stands on
type drawnFor struct {
	serial     uint64
	size       Size
	cols, rows int
	across     int
	mark       image.Rectangle
	surface    color.RGBA
}

// The backdrops drawn last, oldest first, as a window drawn again at the size it had asks for the same one
var drawn struct {
	mu    sync.Mutex
	order []drawnFor
	cells map[drawnFor][][]mosaic.Cell
}

// A color as red, green and blue with nothing showing through it
func opaque(c color.Color) color.RGBA {
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 0xff}
}

// What the backdrop shows in a window that many cells across with that many rows for it, what it is kept by over a surface of the color,
// and whether it could be told, which it can't while a picture of a user's own is still to be read
func planned(w, room int, surface color.Color) (plan, drawnFor, bool) {
	held.mu.Lock()
	defer held.mu.Unlock()
	p, missing := planFor(w, room)
	key := drawnFor{serial: held.serial, size: p.size, cols: p.cols, rows: p.rows, across: p.across, mark: p.mark, surface: opaque(surface)}
	return p, key, len(missing) == 0
}

// The backdrop of a window that many cells across with that many rows for it, over a surface of the color, when it was drawn before and
// is still kept, or holds no picture at all. It costs a lookup, so it may be asked on the UI loop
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

// Draws the backdrop of a window that many cells across with that many rows for it, over a surface of the color: the art of its size in
// cells, as large as the room allows, and the logo as large as the window has room for, at the left end of the tub of icebath's own
// art, or alone where there is no art. It reads and scales the pictures, so it is asked off the UI loop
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
		// A picture that could be read before and can't be now is drawn without, as the backdrop is then told again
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

// Cells of a backdrop as it was told, over the surface, and whether it is to be told again because a picture of a user's own that
// could be read can't be any more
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
	// The art stands at the right of the backdrop, which is wider than it where the logo reaches out of it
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

// The stacked mark in the inks of the wordmark a surface takes, the very letters and stroke the wordmark and the name in text are drawn in
// there: each pixel the stroke's ink where it is red, as the stroke and the dot of the i are, otherwise the letters'. The mark is drawn as
// the solid shape of its letters and stroke, a pixel wholly of it where it is half covered or more and none of it below, so no surface
// shows through a letter of its file that is all but solid, which turns black letters grey on a light surface, and no faint pixel around
// them covers a cell that holds nothing of the mark. Each sample of a cell averages several pixels of the mark at any size it is drawn at,
// so its edges stay smooth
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

// write writes the name into row y from column x in the surface's inks, over cells without art: the longest of its forms that fits the row
// whole from x, and nothing in a row too narrow for every form. With over set, such as on a user's own picture, which may fill every cell,
// it writes over the art's cells too, each letter on its cell's color, and the blanks between the letters and one cell before and after
// the name keep only the picture's color.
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

// The one color a cell of a picture comes to, for a letter to stand on: between its two where it has two, none for a cell that holds none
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
