package pet

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"math"

	"golang.org/x/image/draw"

	"github.com/lotekrelay/icebath/v2/pkg/pictures"
)

// ThumbW is the pixel width of picker thumbnails, twice their usual display size so they stay crisp on high-density displays.
const ThumbW = 96

// Thumb crops a sprite sheet's first cell (the first idle frame) and scales it to ThumbW pixels wide as a PNG, keeping pixel edges.
func Thumb(sheet []byte) ([]byte, error) {
	// The size is checked before decoding, so a small file declaring a huge image is refused instead of filling memory.
	_, width, height, err := pictures.Probe(sheet)
	if err != nil {
		return nil, fmt.Errorf("The sprite sheet could not be decoded: %w", err)
	}
	if width > mostCols*FrameW || height > mostRows*FrameH {
		return nil, fmt.Errorf("The sprite sheet is %dx%d pixels, larger than the %dx%d limit.", width, height, mostCols*FrameW,
			mostRows*FrameH)
	}
	src, _, err := pictures.Read(sheet, int64(mostCols*FrameW)*int64(mostRows*FrameH))
	if err != nil {
		return nil, fmt.Errorf("The sprite sheet could not be decoded: %w", err)
	}
	b := src.Bounds()
	cell := image.Rect(b.Min.X, b.Min.Y, b.Min.X+min(FrameW, b.Dx()), b.Min.Y+min(FrameH, b.Dy()))
	h := max(int(math.Round(float64(ThumbW)*FrameH/FrameW)), 1)
	dst := image.NewNRGBA(image.Rect(0, 0, ThumbW, h))
	draw.NearestNeighbor.Scale(dst, dst.Rect, src, cell, draw.Src, nil)
	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
