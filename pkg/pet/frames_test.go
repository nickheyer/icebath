package pet

import (
	"image"
	"image/color"
	"image/draw"
	"testing"
)

// blankSheet returns an empty sheet of cols by rows cells and its picture, for tests that paint cells.
func blankSheet(cols, rows int) (*Sheet, *image.NRGBA) {
	img := image.NewNRGBA(image.Rect(0, 0, cols*FrameW, rows*FrameH))
	return &Sheet{img: img, cols: cols, rows: rows}, img
}

// paint fills box, in the pixels of cell (row, col), with c.
func paint(img *image.NRGBA, row, col int, box image.Rectangle, c color.NRGBA) {
	draw.Draw(img, box.Add(image.Pt(col*FrameW, row*FrameH)), image.NewUniform(c), image.Point{}, draw.Src)
}

// TestRowsFollowEachLayout checks the row every state plays on the 8-row, 9-row and 11-row layouts, the aliases of wave, jump and
// run, asleep on the idle row, and the idle fallback for a state the layout lacks or a row the sheet does not have.
func TestRowsFollowEachLayout(t *testing.T) {
	cases := []struct {
		rows int
		want map[State]int
	}{
		{8, map[State]int{Idle: 0, Wave: 1, Run: 2, Failed: 3, Review: 4, Jump: 5, Waiting: 0, Asleep: 0}},
		{9, map[State]int{Idle: 0, Wave: 3, Run: 7, Failed: 5, Review: 8, Jump: 4, Waiting: 6, Asleep: 0}},
		{11, map[State]int{Idle: 0, Wave: 3, Run: 7, Failed: 5, Review: 8, Jump: 4, Waiting: 6, Asleep: 0}},
		{3, map[State]int{Idle: 0, Wave: 1, Run: 2, Failed: 0, Review: 0, Jump: 0, Waiting: 0, Asleep: 0}},
	}
	for _, c := range cases {
		for state, want := range c.want {
			if got := Row(state, c.rows); got != want {
				t.Errorf("Row(%s, %d) = %d, want %d", state, c.rows, got, want)
			}
		}
	}
}

// TestAsleepPlaysOneFrame checks that asleep shows only the first idle frame while idle plays the whole row up to its first blank cell.
func TestAsleepPlaysOneFrame(t *testing.T) {
	sheet, img := blankSheet(4, 9)
	for col := range 3 {
		paint(img, 0, col, image.Rect(10, 10, 50, 50), color.NRGBA{R: 200, A: 255})
	}
	if got := len(sheet.Frames(Idle)); got != 3 {
		t.Errorf("Frames(idle) = %d frames, want 3", got)
	}
	if got := len(sheet.Frames(Asleep)); got != 1 {
		t.Errorf("Frames(asleep) = %d frames, want 1", got)
	}
	if got := sheet.Frames(Waiting); got != nil {
		t.Errorf("Frames(waiting) = %d frames on a blank row, want none", len(got))
	}
}

// TestLooksComeInDirectionOrder paints every look cell of an 11-row sheet with its own color and checks that the looks come in
// direction order, row look-1-8 then look-9-16, followed by the neutral frame, that the idle row stops before the neutral column, and
// that one blank look cell takes every look away.
func TestLooksComeInDirectionOrder(t *testing.T) {
	sheet, img := blankSheet(Directions/2, len(Rows)+len(LookRows))
	box := image.Rect(20, 20, 60, 60)
	for d := range Directions {
		paint(img, len(Rows)+d/(Directions/2), d%(Directions/2), box, color.NRGBA{R: uint8(d + 1), A: 255})
	}
	for col := range Directions / 2 {
		paint(img, 0, col, box, color.NRGBA{G: 200, A: 255})
	}
	paint(img, 0, neutralCol, box, color.NRGBA{R: 100, A: 255})
	looks := sheet.Frames(Look)
	if len(looks) != Front+1 || !sheet.CanLook() {
		t.Fatalf("Frames(look) = %d frames (CanLook %v), want %d", len(looks), sheet.CanLook(), Front+1)
	}
	for d, frame := range looks {
		want := uint8(d + 1)
		if d == Front {
			want = 100
		}
		if got := frame.NRGBAAt(30, 30).R; got != want {
			t.Errorf("look %d has red %d, want %d", d, got, want)
		}
	}
	if got := len(sheet.Frames(Idle)); got != neutralCol {
		t.Errorf("Frames(idle) = %d frames on a sheet with looks, want %d", got, neutralCol)
	}
	paint(img, len(Rows)+1, 3, image.Rect(0, 0, FrameW, FrameH), color.NRGBA{})
	if looks := sheet.Looks(); looks != nil || sheet.CanLook() {
		t.Errorf("Looks() = %d frames with a blank look cell, want none", len(looks))
	}
}

// TestBoundsCoverEveryFrame checks that the opaque box of a sheet is the union of the opaque boxes of its frames, and the whole cell
// for a blank sheet.
func TestBoundsCoverEveryFrame(t *testing.T) {
	sheet, img := blankSheet(2, 1)
	if got := sheet.Bounds(); got != image.Rect(0, 0, FrameW, FrameH) {
		t.Errorf("Bounds() of a blank sheet = %v, want the whole cell", got)
	}
	paint(img, 0, 0, image.Rect(10, 20, 50, 60), color.NRGBA{B: 255, A: 255})
	paint(img, 0, 1, image.Rect(30, 10, 80, 40), color.NRGBA{B: 255, A: 255})
	if got, want := sheet.Bounds(), image.Rect(10, 10, 80, 60); got != want {
		t.Errorf("Bounds() = %v, want %v", got, want)
	}
}
