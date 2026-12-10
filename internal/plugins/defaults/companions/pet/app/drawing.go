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

// look renders one pet animation state over a fixed cell block using the selected graphics protocol or text blocks.
type look struct {
	picture    *gfx.Picture
	cols, rows int
}

// count returns the frame count, or 0 if the look has no image.
func (l *look) count() int {
	if l == nil || l.picture == nil {
		return 0
	}
	return l.picture.Count()
}

// show advances the picture to frame and reports whether its rows changed (true only for text-block looks).
func (l *look) show(frame int) bool {
	if l == nil || l.picture == nil {
		return false
	}
	return l.picture.Show(frame)
}

// at returns the rendered frame rows inside the look's cell block.
func (l *look) at(surface color.Color) []string {
	return l.block(l.cols, l.rows, surface)
}

// block renders the current frame centered inside a fixed cols-by-rows cell grid so the surrounding box never resizes.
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

// close releases the look's terminal image resources.
func (l *look) close() {
	if l != nil && l.picture != nil {
		l.picture.Close()
	}
}

// lookKey identifies the parameters for a rendered look.
type lookKey struct {
	revision string
	state    pet.State
	proto    gfx.Protocol
	cw, ch   int
	scale    float64
	width    int
}

// stale reports whether now differs from k in any parameter other than state.
func (k lookKey) stale(now lookKey) bool {
	now.state = k.state
	return k != now
}

// makeLook crops, scales, and encodes the state's frames for key off the UI loop.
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
