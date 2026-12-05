package app

import (
	"image"
	"image/color"
	"math"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// look draws one of a pet's states: a picture of its frames over a block of cols by rows cells. The kit lays the picture out the
// way the terminal draws and the pet's setting asks: kitty cells, pixels that the terminal places over the block, or text blocks.
type look struct {
	picture    *gfx.Picture
	cols, rows int
}

// count returns the number of frames the look goes through, and zero when the look has nothing to draw.
func (l *look) count() int {
	if l == nil || l.picture == nil {
		return 0
	}
	return l.picture.Count()
}

// show moves the look's picture to the frame and reports whether its rows changed with it. Only a text-block look draws each frame in
// other rows. A kitty or positional look keeps its rows, and the kit writes the new frame's picture with the next frame the window
// writes, so a frame of such a look never draws the window again.
func (l *look) show(frame int) bool {
	if l == nil || l.picture == nil {
		return false
	}
	return l.picture.Show(frame)
}

// at returns the shown frame's rows over the surface in a block of exactly the look's own cols by rows cells.
func (l *look) at(surface color.Color) []string {
	return l.block(l.cols, l.rows, surface)
}

// block returns the shown frame's rows over the surface in a block of exactly cols by rows cells: the picture shrunk into the block with
// its proportions kept and set in its middle, blank cells around it. The block keeps its size whatever the picture gives: blank rows while
// the picture is laid out off the UI loop, a smaller picture after the terminal's cell size changed, and blank cells when it can't be
// drawn. So a box drawn around the block never changes size, and the picture never reaches past it. Drawing the block never moves the
// frame, which show does on the caller's clock.
func (l *look) block(cols, rows int, surface color.Color) []string {
	cols, rows = max(cols, 0), max(rows, 0)
	blank := strings.Repeat(" ", cols)
	out := slices.Repeat([]string{blank}, rows)
	if l == nil || l.picture == nil || cols == 0 || rows == 0 {
		return out
	}
	drawn, _ := l.picture.Rows(cols, rows, surface)
	if len(drawn) > rows {
		drawn = drawn[:rows]
	}
	top := (rows - len(drawn)) / 2
	for i, row := range drawn {
		wide := min(ansi.StringWidth(row), cols)
		left := (cols - wide) / 2
		out[top+i] = strings.Repeat(" ", left) + row + "\x1b[m" + strings.Repeat(" ", cols-wide-left)
	}
	return out
}

// close has the terminal delete the look's images.
func (l *look) close() {
	if l != nil && l.picture != nil {
		l.picture.Close()
	}
}

// lookKey is what a look is made for: the sheet by its revision, the state, the protocol that the pet's setting and the terminal give,
// the cell size in pixels, the pet's scale and the columns of text blocks.
type lookKey struct {
	revision string
	state    pet.State
	proto    gfx.Protocol
	cw, ch   int
	scale    float64
	width    int
}

// stale reports whether the key differs from now in its sheet, protocol, cell size, scale or text width, regardless of state.
func (k lookKey) stale(now lookKey) bool {
	now.state = k.state
	return k != now
}

// makeLook draws the state's frames from the sheet as one picture in the mode: in pixels at the pet's scale rounded to whole cells, or
// in text blocks as wide as the Text width setting. Every state is cut to the sheet's common box, so every look takes the same block of
// cells. A state without frames draws the idle frames, and a sheet with nothing to draw makes an empty look. It scales every frame, so it
// runs off the UI loop.
func makeLook(g *gfx.Terminal, sheet *pet.Sheet, box image.Rectangle, key lookKey, mode string) *look {
	frames := sheet.Frames(key.state)
	if len(frames) == 0 {
		frames = sheet.Frames(pet.Idle)
	}
	if len(frames) == 0 || box.Empty() {
		return &look{}
	}
	cw, ch := max(key.cw, 1), max(key.ch, 1)
	pw, ph := pet.Scaled(box, key.scale)
	if key.proto == gfx.None {
		pw = pet.Cols(key.scale, key.width) * cw
		ph = max(int(math.Round(float64(box.Dy())*float64(pw)/float64(box.Dx()))), 1)
	}
	cols := max(int(math.Round(float64(pw)/float64(cw))), 1)
	rows := max(int(math.Round(float64(ph)/float64(ch))), 1)
	w, h := cols*cw, rows*ch
	fitted := pet.Fit(frames, box, w, h)
	pixels := make([][]byte, len(fitted))
	for i, frame := range fitted {
		pixels[i] = frame.Pix
	}
	picture := g.Frames(pixels, w, h)
	picture.Draw(mode)
	return &look{picture: picture, cols: cols, rows: rows}
}
