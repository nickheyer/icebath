package pet

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"math"
	"strings"

	"github.com/charmbracelet/x/ansi/kitty"
	"golang.org/x/image/draw"

	"github.com/nickheyer/icebath/v2/pkg/pictures"
)

// Nominal terminal cell size in pixels, used to size kitty frames to whole cells so the terminal never clips the last row.
const (
	CellW = 8
	CellH = 16
)

// ThumbW is the pixel width of picker thumbnails, twice their usual display size so they stay crisp on dense screens.
const ThumbW = 96

// Cell is one terminal cell drawn with the upper half block: the top pixel as foreground and the bottom pixel as background.
type Cell struct {
	Top, Bottom [4]uint8
}

// Grid fits frames into a half-block grid cols wide (at most MostCols), keeping the opaque box's aspect with two pixel rows per
// terminal row.
func Grid(frames []*image.NRGBA, box image.Rectangle, cols int) ([][][]Cell, int) {
	cols = min(max(cols, 1), MostCols)
	if len(frames) == 0 || box.Empty() {
		return nil, 0
	}
	rows := max(int(math.Round(float64(box.Dy())*float64(cols)/float64(box.Dx())/2)), 1)
	fitted := Fit(frames, box, cols, rows*2)
	out := make([][][]Cell, len(fitted))
	for i, frame := range fitted {
		grid := make([][]Cell, rows)
		for r := range rows {
			line := make([]Cell, cols)
			for c := range cols {
				line[c] = Cell{Top: pixel(frame, c, 2*r), Bottom: pixel(frame, c, 2*r+1)}
			}
			grid[r] = line
		}
		out[i] = grid
	}
	return out, rows
}

// pixel reads one NRGBA pixel, transparent outside the image.
func pixel(img *image.NRGBA, x, y int) [4]uint8 {
	if !(image.Point{X: x, Y: y}).In(img.Rect) {
		return [4]uint8{}
	}
	i := img.PixOffset(x, y)
	return [4]uint8{img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]}
}

// KittyID returns a stable kitty image ID for a pet in 1 through 0x7FFF, so redraws replace the terminal's copy of the image.
func KittyID(name string) uint32 {
	return crc32.ChecksumIEEE([]byte(name))%0x7FFE + 1
}

// KittyColor returns the foreground color that selects a kitty image ID in placeholder text.
func KittyColor(id uint32) string {
	return fmt.Sprintf("#%06x", id&0xFFFFFF)
}

// Placeholder returns kitty placeholder text rows: each row's first cell carries the row diacritic and later cells continue the
// row's columns, painted in the image's foreground color by the client.
func Placeholder(cols, rows int) []string {
	cols, rows = max(cols, 1), max(rows, 1)
	out := make([]string, rows)
	rest := strings.Repeat(string(kitty.Placeholder), cols-1)
	for r := range rows {
		out[r] = string(kitty.Placeholder) + string(kitty.Diacritic(r)) + rest
	}
	return out
}

// Kitty fits frames to whole terminal cells at scale and encodes each as a kitty virtual placement transmit sequence; resending
// the same image ID replaces the frame in place. It returns the encoded frames and the cell grid size.
func Kitty(frames []*image.NRGBA, box image.Rectangle, scale float64, id uint32) ([]string, int, int, error) {
	if len(frames) == 0 || box.Empty() {
		return nil, 0, 0, nil
	}
	pw, ph := Scaled(box, scale)
	cols := max(int(math.Round(float64(pw)/CellW)), 1)
	rows := max(int(math.Round(float64(ph)/CellH)), 1)
	fitted := Fit(frames, box, cols*CellW, rows*CellH)
	out := make([]string, len(fitted))
	for i, frame := range fitted {
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, frame); err != nil {
			return nil, 0, 0, err
		}
		out[i] = kittyAPC(fmt.Sprintf("a=T,U=1,i=%d,c=%d,r=%d,f=100,q=2", id, cols, rows), base64.StdEncoding.EncodeToString(encoded.Bytes()))
	}
	return out, cols, rows, nil
}

// kittyAPC wraps base64 data in kitty graphics escapes, chunked to the protocol's limit with m=1 on every chunk but the last.
func kittyAPC(control, data string) string {
	var b strings.Builder
	for start := 0; start == 0 || start < len(data); start += kitty.MaxChunkSize {
		end := min(start+kitty.MaxChunkSize, len(data))
		more := 0
		if end < len(data) {
			more = 1
		}
		b.WriteString("\x1b_G")
		if start == 0 {
			b.WriteString(control)
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "m=%d;%s\x1b\\", more, data[start:end])
		if end >= len(data) {
			break
		}
	}
	return b.String()
}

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
