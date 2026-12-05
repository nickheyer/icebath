package pet

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/webp"
)

// Alpha at or under which a pixel counts as empty, a cell all of whose pixels are counts as blank
const blankAlpha = 8

// Most cells a sheet may have across and down, past which it is no sheet of a pet and is not decoded
const (
	mostCols = 32
	mostRows = 32
)

// Column of the idle row that holds the neutral frame facing front in a sheet of the second layout, where the six frames of idle end
const neutralCol = 6

// A sheet of a pet decoded: its cells of FrameW by FrameH pixels, one row for each state
type Sheet struct {
	img        *image.NRGBA
	cols, rows int
}

// Sheet of the bytes of a WebP, PNG, GIF or JPEG file: an error for bytes that are no picture, or a picture smaller than one cell or larger
// than a sheet of a pet is
func Decode(data []byte) (*Sheet, error) {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("the sheet is not a readable picture: %w", err)
	}
	cols, rows := config.Width/FrameW, config.Height/FrameH
	switch {
	case cols < 1 || rows < 1:
		return nil, fmt.Errorf("the sheet is %dx%d pixels, smaller than one frame of %dx%d", config.Width, config.Height, FrameW, FrameH)
	case cols > mostCols || rows > mostRows:
		return nil, fmt.Errorf("the sheet is %dx%d pixels, over the pet sheet size limit", config.Width, config.Height)
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("the sheet is not a readable picture: %w", err)
	}
	return &Sheet{img: NRGBA(decoded), cols: cols, rows: rows}, nil
}

// Copy of a picture as straight alpha pixels whose first is at 0,0
func NRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	if n, ok := src.(*image.NRGBA); ok && b.Min == (image.Point{}) {
		return n
	}
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Rect, src, b.Min, draw.Src)
	return out
}

// Cells across and rows of the sheet
func (s *Sheet) Size() (cols, rows int) { return s.cols, s.rows }

// Names of the rows of the sheet, as many as it has, in its layout
func (s *Sheet) Layout() []string {
	layout := Layout(s.rows)
	return layout[:min(len(layout), s.rows)]
}

// The cell of a row and a column
func (s *Sheet) cell(row, col int) *image.NRGBA {
	return s.img.SubImage(image.Rect(col*FrameW, row*FrameH, (col+1)*FrameW, (row+1)*FrameH)).(*image.NRGBA)
}

// Whether the sheet is of the second layout of petdex, whose rows 9 and 10 hold the ways the pet looks
func (s *Sheet) looking() bool { return s.rows >= len(lookingRows) && s.cols >= Directions/2 }

// Frames of a row: its cells up to the first blank one, each a copy. The idle row of the second layout stops before the neutral frame
func (s *Sheet) row(row int) []*image.NRGBA {
	cols := s.cols
	if row == 0 && s.looking() {
		cols = min(cols, neutralCol)
	}
	var frames []*image.NRGBA
	for col := range cols {
		cell := s.cell(row, col)
		if Blank(cell) {
			break
		}
		frames = append(frames, NRGBA(cell))
	}
	return frames
}

// Looks returns the Look frames: one for each of the pet's sixteen look directions, in direction order, then the neutral front-facing
// frame when the sheet has that frame. It returns nil when the sheet uses the first layout or has a blank cell among the sixteen.
func (s *Sheet) Looks() []*image.NRGBA {
	if !s.looking() {
		return nil
	}
	frames := make([]*image.NRGBA, 0, Directions+1)
	for d := range Directions {
		cell := s.cell(len(Rows)+d/(Directions/2), d%(Directions/2))
		if Blank(cell) {
			return nil
		}
		frames = append(frames, NRGBA(cell))
	}
	if neutral := s.cell(0, neutralCol); !Blank(neutral) {
		frames = append(frames, NRGBA(neutral))
	}
	return frames
}

// Whether the pet can look around: its sheet holds the sixteen ways it looks
func (s *Sheet) CanLook() bool { return len(s.Looks()) >= Directions }

// Frames the state is drawn with: those of its row, the first of idle alone for asleep, the ways it looks for Look. None for a sheet whose
// row is blank
func (s *Sheet) Frames(state State) []*image.NRGBA {
	if state == Look {
		return s.Looks()
	}
	frames := s.row(Row(state, s.rows))
	if state == Asleep && len(frames) > 1 {
		frames = frames[:1]
	}
	return frames
}

// Frames of every row of the sheet, by its name
func (s *Sheet) Counts() map[string]int {
	counts := map[string]int{}
	for row, name := range s.Layout() {
		counts[name] = len(s.row(row))
	}
	return counts
}

// Whether every pixel of a picture is empty
func Blank(img *image.NRGBA) bool {
	b := img.Rect
	for y := b.Min.Y; y < b.Max.Y; y++ {
		row := img.Pix[img.PixOffset(b.Min.X, y):img.PixOffset(b.Max.X, y)]
		for i := 3; i < len(row); i += 4 {
			if row[i] > blankAlpha {
				return false
			}
		}
	}
	return true
}

// Smallest box holding every pixel that is not empty of every frame of every state the sheet draws, in the pixels of one cell. The whole
// cell for a sheet with none
func (s *Sheet) Bounds() image.Rectangle {
	box := image.Rectangle{}
	for row := range s.rows {
		for _, frame := range s.row(row) {
			box = box.Union(Opaque(frame))
		}
	}
	if s.looking() {
		box = box.Union(Opaque(s.cell(0, neutralCol)))
	}
	if box.Empty() {
		return image.Rect(0, 0, FrameW, FrameH)
	}
	return box
}

// Smallest box holding every pixel of the picture that is not empty, empty for a blank one
func Opaque(img *image.NRGBA) image.Rectangle {
	b := img.Rect
	x0, y0, x1, y1 := b.Dx(), b.Dy(), 0, 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		row := img.Pix[img.PixOffset(b.Min.X, y):img.PixOffset(b.Max.X, y)]
		for i := 3; i < len(row); i += 4 {
			if row[i] > blankAlpha {
				x, ry := i/4, y-b.Min.Y
				x0, y0, x1, y1 = min(x0, x), min(y0, ry), max(x1, x+1), max(y1, ry+1)
			}
		}
	}
	if x1 <= x0 || y1 <= y0 {
		return image.Rectangle{}
	}
	return image.Rect(x0, y0, x1, y1)
}

// Problem of a sheet a pet can't be drawn from: one whose idle row is blank. nil for a sheet that draws
func (s *Sheet) Check() error {
	if len(s.row(0)) == 0 {
		return errors.New("the sheet's first row, the idle pose, is blank")
	}
	return nil
}
