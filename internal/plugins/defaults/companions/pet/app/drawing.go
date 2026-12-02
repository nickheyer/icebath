package app

import (
	"image"
	"image/color"
	"math"

	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// One state of a pet as it is drawn: a picture of its frames over a box of cells, which the kit lays out as the terminal draws and the
// pet's own setting asks, kitty cells, pixels the terminal places over the box or text blocks
type look struct {
	picture *gfx.Picture
	// Cells across and down the box the pet takes
	cols, rows int
}

// Count of frames the look goes through
func (l *look) count() int {
	if l.picture == nil {
		return 0
	}
	return l.picture.Count()
}

// Rows of the frame over the surface as the kit lays the picture out, those standing in for it while it is laid out off the UI loop
func (l *look) at(frame int, surface color.Color) []string {
	if l.picture == nil {
		return nil
	}
	l.picture.Show(frame)
	rows, _ := l.picture.Rows(l.cols, l.rows, surface)
	return rows
}

// Lets go of the look, the terminal letting go of its images
func (l *look) close() {
	if l.picture != nil {
		l.picture.Close()
	}
}

// What a look is made for: the sheet by its revision, the state, the way it is drawn as the pet's setting and the terminal give it, the
// size of a cell, the size of the pet and the columns of text blocks
type lookKey struct {
	revision string
	state    pet.State
	proto    gfx.Protocol
	cw, ch   int
	scale    float64
	width    int
}

// Draws one state of a sheet whose frames fill the box as a picture of its frames drawn as the mode asks: in pixels at the size of the pet,
// scaled to whole cells of the terminal, or in text blocks the columns of Text pet width across; a state without frames is drawn as the pet
// at rest. It scales every frame, so it runs off the UI loop
func makeLook(g *gfx.Terminal, sheet *pet.Sheet, box image.Rectangle, key lookKey, mode string) *look {
	frames := sheet.Frames(key.state)
	if len(frames) == 0 {
		frames = sheet.Frames(pet.Idle)
	}
	if len(frames) == 0 || box.Dx() <= 0 || box.Dy() <= 0 {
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
