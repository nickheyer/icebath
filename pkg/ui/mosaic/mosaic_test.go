package mosaic

import (
	"image"
	"image/color"
	"math"
	"testing"
)

var (
	white = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	black = color.NRGBA{A: 0xff}
)

// picture returns a w by h picture with each pixel set to the color that in returns for its coordinates.
func picture(w, h int, in func(x, y int) color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, in(x, y))
		}
	}
	return img
}

// shape returns a picture of one cell, one pixel per sample, white where in returns true and black elsewhere.
func shape(in func(x, y int) bool) *image.NRGBA {
	return picture(Sub, Sub, func(x, y int) color.NRGBA {
		if in(x, y) {
			return white
		}
		return black
	})
}

func opaque(c color.NRGBA) color.RGBA { return color.RGBA{R: c.R, G: c.G, B: c.B, A: 0xff} }

func TestCanvasWithNothingOnItIsClear(t *testing.T) {
	cells := New(3, 2).Cells(black)
	if len(cells) != 2 || len(cells[0]) != 3 {
		t.Fatalf("got %d rows of %d cells, want 2 rows of 3", len(cells), len(cells[0]))
	}
	for y, row := range cells {
		for x, cell := range row {
			if !cell.Clear() || cell.Glyph != " " {
				t.Errorf("cell %d,%d is %+v, want a clear space", x, y, cell)
			}
		}
	}
}

func TestOneColorFillsACellWithoutAGlyph(t *testing.T) {
	red := color.NRGBA{R: 0xc8, G: 0x10, B: 0x2e, A: 0xff}
	canvas := New(2, 1)
	canvas.Draw(picture(40, 40, func(int, int) color.NRGBA { return red }), image.Rect(0, 0, 40, 40), 0, 0, 2*Sub, Sub)
	for x, cell := range canvas.Cells(black)[0] {
		if want := (Cell{Glyph: " ", Bg: opaque(red)}); cell != want {
			t.Errorf("cell %d is %+v, want %+v", x, cell, want)
		}
	}
}

func TestEdgeInsideACellTakesTheGlyphThatDrawsIt(t *testing.T) {
	const half = Sub / 2
	for _, tc := range []struct {
		name   string
		in     func(x, y int) bool
		glyph  string
		fg, bg color.NRGBA
	}{
		{"top half", func(_, y int) bool { return y < half }, "▀", white, black},
		{"bottom half", func(_, y int) bool { return y >= half }, "▀", black, white},
		{"left half", func(x, _ int) bool { return x < half }, "▌", white, black},
		{"top left quarter", func(x, y int) bool { return x < half && y < half }, "▘", white, black},
		{"bottom right quarter", func(x, y int) bool { return x >= half && y >= half }, "▗", white, black},
		{"opposite quarters", func(x, y int) bool { return (x < half) == (y < half) }, "▚", white, black},
		{"bottom eighth", func(_, y int) bool { return y >= Sub-1 }, "▁", white, black},
		{"bottom quarter", func(_, y int) bool { return y >= Sub-2 }, "▂", white, black},
		{"bottom seven eighths", func(_, y int) bool { return y >= 1 }, "▇", white, black},
		{"top eighth", func(_, y int) bool { return y < 1 }, "▇", black, white},
		{"left three eighths", func(x, _ int) bool { return x < 3 }, "▍", white, black},
		{"left five eighths", func(x, _ int) bool { return x < 5 }, "▋", white, black},
		{"right eighth", func(x, _ int) bool { return x >= Sub-1 }, "▉", black, white},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canvas := New(1, 1)
			canvas.Draw(shape(tc.in), image.Rect(0, 0, Sub, Sub), 0, 0, Sub, Sub)
			got := canvas.Cells(black)[0][0]
			if want := (Cell{Glyph: tc.glyph, Fg: opaque(tc.fg), Bg: opaque(tc.bg)}); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestSampleIsTheAverageOfItsPixelsInLinearLight(t *testing.T) {
	canvas := New(1, 1)
	canvas.Draw(picture(2, 2, func(x, _ int) color.NRGBA {
		if x == 0 {
			return black
		}
		return white
	}), image.Rect(0, 0, 2, 2), 0, 0, 1, 1)
	for k, want := range []float32{0.5, 0.5, 0.5, 1} {
		if got := canvas.pix[k]; math.Abs(float64(got-want)) > 1e-6 {
			t.Errorf("part %d of the sample is %v, want %v", k, got, want)
		}
	}
	// Half the light of white is a good deal lighter than the middle of the values a file keeps
	if got := screened(0.5); math.Abs(float64(got)-0.7354) > 1e-3 {
		t.Errorf("half the light of white shows as %v, want 0.7354", got)
	}
}

func TestSampleOfUnevenSharesWeighsItsPixelsByWhatLiesUnderIt(t *testing.T) {
	// Three pixels to two samples: each sample covers one full pixel and half of the middle pixel
	canvas := New(1, 1)
	canvas.Draw(picture(3, 1, func(x, _ int) color.NRGBA {
		if x == 1 {
			return white
		}
		return black
	}), image.Rect(0, 0, 3, 1), 0, 0, 2, 1)
	for i := range 2 {
		if got := canvas.pix[4*i]; math.Abs(float64(got)-1.0/3) > 1e-6 {
			t.Errorf("the light in sample %d is %v, want a third", i, got)
		}
	}
}

func TestPictureDrawnOverAnotherCoversItByItsCover(t *testing.T) {
	blue := color.NRGBA{B: 0xff, A: 0xff}
	veil := color.NRGBA{R: 0xff, A: 0x80}
	canvas := New(1, 1)
	whole := image.Rect(0, 0, Sub, Sub)
	canvas.Draw(picture(Sub, Sub, func(int, int) color.NRGBA { return blue }), whole, 0, 0, Sub, Sub)
	canvas.Draw(picture(Sub, Sub, func(int, int) color.NRGBA { return veil }), whole, 0, 0, Sub, Sub)
	cover := float32(0x80) / 255
	for k, want := range []float32{cover, 0, 1 - cover, 1} {
		if got := canvas.pix[k]; math.Abs(float64(got-want)) > 1e-6 {
			t.Errorf("part %d of the sample is %v, want %v", k, got, want)
		}
	}
}

func TestWhatAPictureLeavesUncoveredShowsTheSurface(t *testing.T) {
	surface := color.RGBA{R: 0x0c, G: 0x11, B: 0x20, A: 0xff}
	canvas := New(2, 1)
	canvas.Draw(picture(4, 8, func(int, int) color.NRGBA { return white }), image.Rect(0, 0, 4, 8), 0, 0, Sub/2, Sub)
	cells := canvas.Cells(surface)[0]
	if want := (Cell{Glyph: "▌", Fg: opaque(white), Bg: surface}); cells[0] != want {
		t.Errorf("the cell half under the picture is %+v, want %+v", cells[0], want)
	}
	if !cells[1].Clear() {
		t.Errorf("the cell the picture does not reach is %+v, want it clear", cells[1])
	}
}

func TestPictureIsCutToItsPartAndToTheCanvas(t *testing.T) {
	// Only the white right half of the picture is drawn, with one cell beyond the canvas on the left and one cell past its right edge
	img := picture(16, 8, func(x, _ int) color.NRGBA {
		if x >= 8 {
			return white
		}
		return color.NRGBA{R: 0xff, A: 0xff}
	})
	canvas := New(2, 1)
	canvas.Draw(img, image.Rect(8, 0, 16, 8), -Sub, 0, 4*Sub, Sub)
	for x, cell := range canvas.Cells(black)[0] {
		if want := (Cell{Glyph: " ", Bg: opaque(white)}); cell != want {
			t.Errorf("cell %d is %+v, want %+v", x, cell, want)
		}
	}
	// A picture drawn fully outside the canvas, or into zero samples, leaves the canvas clear
	empty := New(1, 1)
	empty.Draw(img, img.Bounds(), 5*Sub, 0, Sub, Sub)
	empty.Draw(img, img.Bounds(), 0, -2*Sub, Sub, Sub)
	empty.Draw(img, img.Bounds(), 0, 0, 0, Sub)
	empty.Draw(img, image.Rect(40, 40, 50, 50), 0, 0, Sub, Sub)
	if cell := empty.Cells(black)[0][0]; !cell.Clear() {
		t.Errorf("the cell is %+v, want it clear", cell)
	}
}

func TestSoftEdgeKeepsTheTonesOnEachSideOfIt(t *testing.T) {
	// A ramp from black at the left to white at the right splits down the middle, each side in the tone it averages to
	canvas := New(1, 1)
	canvas.Draw(picture(Sub, 1, func(x, _ int) color.NRGBA {
		v := uint8(x * 255 / (Sub - 1))
		return color.NRGBA{R: v, G: v, B: v, A: 0xff}
	}), image.Rect(0, 0, Sub, 1), 0, 0, Sub, Sub)
	got := canvas.Cells(black)[0][0]
	if got.Glyph != "▌" {
		t.Fatalf("the ramp is drawn with %q, want it split down the middle", got.Glyph)
	}
	if got.Fg.R >= got.Bg.R || got.Fg.R == 0 || got.Bg.R == 0xff {
		t.Errorf("the ramp is drawn %v beside %v, want the dark half at the left and neither end's own tone", got.Fg, got.Bg)
	}
}
