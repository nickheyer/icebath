package pet

import (
	"errors"
	"fmt"
	"image"
	"image/draw"

	"github.com/lotekrelay/icebath/v2/pkg/pictures"
)

// Alpha threshold at or below which a pixel is treated as transparent.
const blankAlpha = 8

// Maximum grid dimensions allowed when decoding a sprite sheet.
const (
	mostCols = 32
	mostRows = 32
)

// Maximum pixel count for a sprite sheet within mostCols by mostRows frames, including a partial border frame on each edge.
const sheetPixels = int64((mostCols+1)*FrameW) * int64((mostRows+1)*FrameH)

// Column index in row 0 reserved for the front-facing neutral frame in v2 sheets.
const neutralCol = 6

// Sheet represents a decoded sprite sheet grid of FrameW-by-FrameH cells.
type Sheet struct {
	img        *image.NRGBA
	cols, rows int
}

// Decode parses WebP, PNG, GIF, JPEG, BMP, TIFF, ICO, AVIF or HEIC image bytes into a Sheet, validating grid dimensions from the
// header before decoding through the guarded pictures reader.
func Decode(data []byte) (*Sheet, error) {
	_, width, height, err := pictures.Probe(data)
	if err != nil {
		return nil, fmt.Errorf("invalid sprite sheet image: %w", err)
	}
	cols, rows := width/FrameW, height/FrameH
	switch {
	case cols < 1 || rows < 1:
		return nil, fmt.Errorf("sprite sheet is %dx%d pixels, smaller than minimum %dx%d frame", width, height, FrameW, FrameH)
	case cols > mostCols || rows > mostRows:
		return nil, fmt.Errorf("sprite sheet is %dx%d pixels, exceeding maximum size limit", width, height)
	}
	decoded, _, err := pictures.Read(data, sheetPixels)
	if err != nil {
		return nil, fmt.Errorf("invalid sprite sheet image: %w", err)
	}
	return &Sheet{img: NRGBA(decoded), cols: cols, rows: rows}, nil
}

// NRGBA normalizes src to a zero-origin *image.NRGBA image.
func NRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	if n, ok := src.(*image.NRGBA); ok && b.Min == (image.Point{}) {
		return n
	}
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Rect, src, b.Min, draw.Src)
	return out
}

// Size returns the column and row counts of the sprite sheet.
func (s *Sheet) Size() (cols, rows int) { return s.cols, s.rows }

// Layout returns the state names for each row present in the sheet.
func (s *Sheet) Layout() []string {
	layout := Layout(s.rows)
	return layout[:min(len(layout), s.rows)]
}

// cell returns the FrameW-by-FrameH sub-image at (row, col).
func (s *Sheet) cell(row, col int) *image.NRGBA {
	return s.img.SubImage(image.Rect(col*FrameW, row*FrameH, (col+1)*FrameW, (row+1)*FrameH)).(*image.NRGBA)
}

// looking reports whether the sheet is large enough to contain the v2 directional look rows.
func (s *Sheet) looking() bool { return s.rows >= len(lookingRows()) && s.cols >= Directions/2 }

// row extracts non-blank frames from row up to the first blank cell (stopping before neutralCol on row 0 in v2 sheets).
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

// Looks returns the 16 directional look frames followed by the optional neutral frame, or nil if unavailable or incomplete.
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

// CanLook reports whether the sheet provides all 16 directional look frames.
func (s *Sheet) CanLook() bool { return len(s.Looks()) >= Directions }

// Frames returns the animation frames for state, or nil if the corresponding row is blank.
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

// Counts returns the non-blank frame count for each row name in the sheet layout.
func (s *Sheet) Counts() map[string]int {
	counts := map[string]int{}
	for row, name := range s.Layout() {
		counts[name] = len(s.row(row))
	}
	return counts
}

// Blank reports whether every pixel in img has alpha at or below blankAlpha.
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

// Bounds returns the union bounding box of non-transparent pixels across all frames, or the full cell rect if blank.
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

// Opaque returns the tightest bounding box of pixels above blankAlpha, or an empty rectangle if blank.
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

// Check validates that the sheet has at least one non-blank idle frame.
func (s *Sheet) Check() error {
	if len(s.row(0)) == 0 {
		return errors.New("sprite sheet idle row (row 0) is blank")
	}
	return nil
}
