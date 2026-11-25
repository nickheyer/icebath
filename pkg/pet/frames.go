package pet

import (
	"image"
	"image/color"
	"math"

	"golang.org/x/image/draw"
)

// Pixels across and down a pet whose frames fill the box is drawn at, at the size given: at least one each way
func Scaled(box image.Rectangle, scale float64) (w, h int) {
	scale = Clamp(scale)
	return max(int(math.Round(float64(box.Dx())*scale)), 1), max(int(math.Round(float64(box.Dy())*scale)), 1)
}

// Frames cut to the box and scaled to w by h pixels, each a new picture
func Fit(frames []*image.NRGBA, box image.Rectangle, w, h int) []*image.NRGBA {
	out := make([]*image.NRGBA, len(frames))
	for i, frame := range frames {
		src := frame.SubImage(box.Add(frame.Rect.Min))
		dst := image.NewNRGBA(image.Rect(0, 0, max(w, 1), max(h, 1)))
		draw.CatmullRom.Scale(dst, dst.Rect, src, src.Bounds(), draw.Src, nil)
		out[i] = dst
	}
	return out
}

// One cell of a pet drawn in text blocks: the pixel of its upper half and the one of its lower half
type Cell struct {
	Top, Bottom color.NRGBA
}

// Rows of a frame drawn in text blocks cols cells wide, as many rows as keep its shape with each cell two pixels high
func Cells(frame *image.NRGBA, cols int) [][]Cell {
	cols = max(cols, 1)
	b := frame.Rect
	rows := max(int(math.Round(float64(cols)*float64(b.Dy())/float64(max(b.Dx(), 1))/2)), 1)
	small := image.NewNRGBA(image.Rect(0, 0, cols, rows*2))
	draw.CatmullRom.Scale(small, small.Rect, frame, b, draw.Src, nil)
	grid := make([][]Cell, rows)
	for y := range rows {
		grid[y] = make([]Cell, cols)
		for x := range cols {
			grid[y][x] = Cell{Top: small.NRGBAAt(x, 2*y), Bottom: small.NRGBAAt(x, 2*y+1)}
		}
	}
	return grid
}
