package brand

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/assets"
	"github.com/nickheyer/icebath/v2/pkg/ui/mosaic"
)

var (
	night = color.RGBA{R: 0x0c, G: 0x11, B: 0x20, A: 0xff}
	paper = color.RGBA{R: 0xfa, G: 0xfb, B: 0xfd, A: 0xff}
)

func TestArtIsTheSizeBannersAreCutTo(t *testing.T) {
	config, err := png.DecodeConfig(bytes.NewReader(assets.BannerArt))
	if err != nil {
		t.Fatal(err)
	}
	if config.Width != artWidth || config.Height != artHeight {
		t.Errorf("the art is %d by %d, and banners are cut to %d by %d", config.Width, config.Height, artWidth, artHeight)
	}
}

func TestFitTakesTheWidestBannerABoxHolds(t *testing.T) {
	for _, tc := range []struct{ cols, rows, across, down int }{
		{cols: 240, rows: 60, across: Widest, down: 30},
		{cols: 132, rows: 40, across: 132, down: 25},
		{cols: 200, rows: 24, across: 130, down: 24},
		{cols: 100, rows: 15, across: 82, down: 15},
		{cols: Least, rows: 14, across: Least, down: 14},
		{cols: Least - 1, rows: 40},
		{cols: 200, rows: 12},
		{cols: 0, rows: 0},
	} {
		if across, down := Fit(tc.cols, tc.rows); across != tc.across || down != tc.down {
			t.Errorf("a box of %d by %d holds a banner of %d by %d, want %d by %d", tc.cols, tc.rows, across, down, tc.across, tc.down)
		}
	}
}

// inksOf returns the mean colors for the nearly opaque wordmark pixels, split between the pixels nearer the letter ink and the pixels nearer
// the stroke ink
func inksOf(t *testing.T, data []byte, letters, stroke color.RGBA) (color.RGBA, color.RGBA) {
	t.Helper()
	img, err := decode(data)
	if err != nil {
		t.Fatal(err)
	}
	far := func(p []uint8, c color.RGBA) int {
		dr, dg, db := int(p[0])-int(c.R), int(p[1])-int(c.G), int(p[2])-int(c.B)
		return dr*dr + dg*dg + db*db
	}
	var sums [2][3]int
	var counts [2]int
	for at := 0; at < len(img.Pix); at += 4 {
		p := img.Pix[at : at+4]
		if p[3] < 0xf0 {
			continue
		}
		which := 0
		if far(p, stroke) < far(p, letters) {
			which = 1
		}
		for k := range 3 {
			sums[which][k] += int(p[k])
		}
		counts[which]++
	}
	mean := func(which int) color.RGBA {
		if counts[which] == 0 {
			t.Fatalf("the wordmark has no pixels of one of its inks")
		}
		n, sum := counts[which], sums[which]
		return color.RGBA{R: uint8((sum[0] + n/2) / n), G: uint8((sum[1] + n/2) / n), B: uint8((sum[2] + n/2) / n), A: 0xff}
	}
	return mean(0), mean(1)
}

func TestInksAreThoseOfTheWordmarks(t *testing.T) {
	near := func(a, b color.RGBA) bool {
		within := func(x, y uint8) bool { return max(x, y)-min(x, y) <= 6 }
		return within(a.R, b.R) && within(a.G, b.G) && within(a.B, b.B)
	}
	for _, tc := range []struct {
		name            string
		data            []byte
		letters, stroke color.RGBA
	}{
		{"for dark surfaces", assets.BannerTextWhite, paleLetters, paleStroke},
		{"for light surfaces", assets.BannerTextBlack, darkLetters, darkStroke},
	} {
		letters, stroke := inksOf(t, tc.data, tc.letters, tc.stroke)
		if !near(letters, tc.letters) || !near(stroke, tc.stroke) {
			t.Errorf("the wordmark %s is drawn in %v with a stroke in %v, and the name is written in %v and %v", tc.name, letters, stroke,
				tc.letters, tc.stroke)
		}
	}
}

func TestSurfaceTakesTheInksThatStandOutOnIt(t *testing.T) {
	if letters, stroke := Inks(night); letters != paleLetters || stroke != paleStroke {
		t.Errorf("a dark surface takes %v and %v, want the pale letters and their stroke", letters, stroke)
	}
	if letters, stroke := Inks(paper); letters != darkLetters || stroke != darkStroke {
		t.Errorf("a light surface takes %v and %v, want the dark letters and their stroke", letters, stroke)
	}
}

// filled counts the cells in box that are not clear
func filled(cells [][]mosaic.Cell, box image.Rectangle) int {
	n := 0
	for y := box.Min.Y; y < box.Max.Y; y++ {
		for x := box.Min.X; x < box.Max.X; x++ {
			if !cells[y][x].Clear() {
				n++
			}
		}
	}
	return n
}

// markCells returns the cells that the wordmark reaches in a banner cols cells across, in a window with the same width, with a spare cell
// at each side
func markCells(cols int) image.Rectangle {
	box := onArt(image.Pt(markWidth, markHeight), cols, cols, Rows(cols))
	return image.Rect(box.Min.X/mosaic.Sub-1, box.Min.Y/mosaic.Sub, (box.Max.X-1)/mosaic.Sub+2, (box.Max.Y-1)/mosaic.Sub+1)
}

// banner draws the icebath banner cols cells across over the surface in a window that fits the banner exactly
func banner(t *testing.T, cols int, surface color.RGBA) [][]mosaic.Cell {
	t.Helper()
	back, err := Draw(cols, Rows(cols), surface)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Corner {
		t.Fatalf("the banner %d across goes into the middle of its window, want its corner", cols)
	}
	return back.Cells
}

// named composes the icebath art cols cells across with the name written into it in text, the way a banner too narrow for the wordmark
// draws it
func named(t *testing.T, cols int, surface color.RGBA) [][]mosaic.Cell {
	t.Helper()
	cells, _, err := compose(plan{size: Medium, cols: cols, rows: Rows(cols), across: cols, ownArt: true, named: true}, surface)
	if err != nil {
		t.Fatal(err)
	}
	return cells
}

func TestBannerHoldsTheArtWithTheWordmarkInItsOpenSpace(t *testing.T) {
	for _, cols := range []int{Marked, 128, Widest} {
		rows := Rows(cols)
		bare, cells := named(t, cols, night), banner(t, cols, night)
		if len(cells) != rows || len(cells[0]) != cols {
			t.Fatalf("the banner %d across is %d rows of %d cells, want %d rows of %d", cols, len(cells), len(cells[0]), rows, cols)
		}
		if cells[rows-1][cols-1].Clear() || cells[rows-1][cols/2].Clear() {
			t.Errorf("the banner %d across leaves its bottom edge clear, where the tub runs off it", cols)
		}
		if !cells[0][0].Clear() {
			t.Errorf("the banner %d across holds %+v in its top left corner, which the art leaves open", cols, cells[0][0])
		}
		// The art leaves the wordmark's place open but for the name written there instead, and the wordmark fills it
		box := markCells(cols)
		if n := filled(bare, box); n > len([]rune(Name)) {
			t.Errorf("the art %d across fills %d cells where the wordmark goes, want only the name written there", cols, n)
		}
		if n := filled(cells, box); n < cols/2 {
			t.Errorf("the banner %d across fills %d wordmark cells, want the wordmark drawn", cols, n)
		}
	}
}

func TestNarrowBannerWritesTheNameWhereTheArtIsOpen(t *testing.T) {
	letters, stroke := Inks(night)
	for cols := Least; cols < Marked; cols++ {
		cells := banner(t, cols, night)
		x, y := int(float64(cols)*markLeft+0.5)+1, int(float64(Rows(cols))*nameTop+0.5)
		for i, r := range []rune(Name) {
			want := mosaic.Cell{Glyph: string(r), Fg: letters}
			switch string(r) {
			case " ":
				want = mosaic.Cell{Glyph: " "}
			case Stroke:
				want.Fg = stroke
			}
			if got := cells[y][x+i]; got != want {
				t.Fatalf("the banner %d across holds %+v at letter %d of the name, want %+v", cols, got, i, want)
			}
		}
	}
}

func TestLightSurfaceTakesTheDarkWordmark(t *testing.T) {
	cells := banner(t, Marked, paper)
	box, dark := markCells(Marked), 0
	for y := box.Min.Y; y < box.Max.Y; y++ {
		for x := box.Min.X; x < box.Max.X; x++ {
			if c := cells[y][x]; c.Fg.A != 0 && c.Fg.R < 0x60 || c.Bg.A != 0 && c.Bg.R < 0x60 {
				dark++
			}
		}
	}
	if dark < Marked/4 {
		t.Errorf("the banner on a light surface has %d dark wordmark cells, want dark wordmark letters", dark)
	}
}

func TestSameBannerIsDrawnOnce(t *testing.T) {
	first, again, other := banner(t, Least, night), banner(t, Least, night), banner(t, Least, paper)
	if &first[0] != &again[0] {
		t.Error("the same banner asked for again was drawn again")
	}
	if &first[0] == &other[0] {
		t.Error("a banner over another surface is the one drawn before")
	}
	// A window with one more row fits the same banner and gets the banner already drawn
	wider, ok := Drawn(Least, Rows(Least)+1, night)
	if !ok || &wider.Cells[0] != &first[0] {
		t.Error("a window with a row to spare did not take the banner drawn for one without")
	}
}

// painted writes a w by h picture in one color as a PNG file with the given name in a test folder, and returns the file path
func painted(t *testing.T, name string, w, h int, ink color.NRGBA) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = ink.R, ink.G, ink.B, ink.A
	}
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// put sets the backdrop picture for each slot for the rest of the test, and restores the default picture after the test
func put(t *testing.T, picture string, slots ...Slot) {
	t.Helper()
	for _, slot := range slots {
		Put(slot, picture)
		t.Cleanup(func() { Put(slot, Default(slot)) })
	}
}

// every returns the art slots, or the logo slots, for every size
func every(logo bool) []Slot {
	var slots []Slot
	for _, size := range Sizes() {
		slots = append(slots, Slot{Logo: logo, Size: size})
	}
	return slots
}

// near reports whether two colors have the same alpha and differ by at most 2 in each color channel, which covers the rounding error from
// scaling in linear light and converting back
func near(a, b color.RGBA) bool {
	off := func(x, y uint8) bool { return max(x, y)-min(x, y) > 2 }
	return a.A == b.A && !off(a.R, b.R) && !off(a.G, b.G) && !off(a.B, b.B)
}

// all reports whether every cell is filled with the ink color, either as its background or as the color for a visible glyph, so cells
// with name letters count when the ink is behind the letter
func all(cells [][]mosaic.Cell, ink color.RGBA) bool {
	for _, row := range cells {
		for _, cell := range row {
			if !near(cell.Bg, ink) && (cell.Glyph == " " || !near(cell.Fg, ink)) {
				return false
			}
		}
	}
	return true
}

var (
	red  = color.RGBA{R: 0xc8, G: 0x14, B: 0x1e, A: 0xff}
	blue = color.RGBA{R: 0x14, G: 0x28, B: 0xc8, A: 0xff}
)

func TestBackdropIsIcebathByDefault(t *testing.T) {
	for _, size := range Sizes() {
		art, logo := Default(Slot{Size: size}), Default(Slot{Logo: true, Size: size})
		if logo != Own || (art == Own) != (size != Small) || (art == None) != (size == Small) {
			t.Errorf("at size %d the default art is %q and the default logo %q, want the icebath picture for both except the Small art", size,
				art, logo)
		}
	}
	// A small window shows only the icebath stacked mark, because the logo there has no art under it and no room for the wordmark. A
	// window too small for a readable stacked mark shows only the name
	back, err := Draw(40, 12, night)
	if err != nil || back.Cells == nil || back.Named || back.Corner || len(back.Cells) > 12 || len(back.Cells[0]) > 40 {
		t.Errorf("a small window draws %d rows, the name alone: %v, in its corner: %v, %v, want the stacked mark in its middle",
			len(back.Cells), back.Named, back.Corner, err)
	}
	if back, err := Draw(20, 6, night); err != nil || back.Cells != nil || !back.Named {
		t.Errorf("a window of 20 by 6 draws %d rows, the name alone: %v, %v, want the name alone", len(back.Cells), back.Named, err)
	}
	if !Mark(40, 12) || !Mark(200, 60) {
		t.Error("the default logo is not reported as the icebath logo")
	}
}

func TestPictureWithNoneShowsNothing(t *testing.T) {
	put(t, None, every(true)...)
	if back, ok := Drawn(40, 12, night); !ok || back.Cells != nil || back.Named {
		t.Errorf("a small window with no art and no logo draws %d rows, the name: %v, want nothing", len(back.Cells), back.Named)
	}
	if Mark(40, 12) {
		t.Error("a logo set to None is reported as the icebath logo")
	}
	// The art is drawn without a logo
	bare := banner(t, Least, night)
	cols := Least
	x, y := int(float64(cols)*markLeft+0.5)+1, int(float64(Rows(cols))*nameTop+0.5)
	if !bare[y][x].Clear() {
		t.Errorf("the art with no logo holds %+v where the name was written", bare[y][x])
	}
	put(t, None, every(false)...)
	if back, err := Draw(200, 60, night); err != nil || back.Cells != nil || back.Named || back.Corner {
		t.Errorf("a large window with no art and no logo draws %d rows, the name: %v, %v, want nothing", len(back.Cells), back.Named, err)
	}
}

func TestWordmarksAreAsWideForTheirHeightAsTheRoomForOneIsToldBy(t *testing.T) {
	for _, surface := range []color.RGBA{night, paper} {
		_, mark, err := pictures(surface, true)
		if err != nil {
			t.Fatal(err)
		}
		got, want := float64(mark.Bounds().Dx())/float64(mark.Bounds().Dy()), float64(markWidth)/float64(markHeight)
		if got < want*0.98 || got > want*1.02 {
			t.Errorf("a wordmark is %v, %.2f times as wide as tall, and the wordmark room assumes %.2f times", mark.Bounds().Size(), got, want)
		}
	}
}

// leftOf counts the cells that are not clear in the columns before x
func leftOf(cells [][]mosaic.Cell, x int) int {
	n := 0
	for _, row := range cells {
		for _, cell := range row[:x] {
			if !cell.Clear() {
				n++
			}
		}
	}
	return n
}

// The logo size follows the window room and not the art size. When the art is small because the window is short of rows, the wordmark
// extends past the art into the free room on its left side rather than giving way to the name in text
func TestLogoIsSizedByTheRoomOfTheWindowNotByTheArt(t *testing.T) {
	back, err := Draw(180, 20, night)
	if err != nil {
		t.Fatal(err)
	}
	art, _ := Fit(180, 20)
	if art >= Marked || !back.Corner || len(back.Cells) != 20 {
		t.Fatalf("a window of 180 by 20 draws art %d cells across in %d rows, in its corner: %v", art, len(back.Cells), back.Corner)
	}
	cols := len(back.Cells[0])
	if cols <= art || cols > 180 {
		t.Fatalf("the backdrop is %d cells across with art %d cells across in a window of 180, want the logo to extend left past the art",
			cols, art)
	}
	if n := leftOf(back.Cells, cols-art); n < 5 {
		t.Errorf("%d cells on the left side of the art have the wordmark, want the wordmark drawn there", n)
	}
	// In a window exactly as wide as its art, the wordmark sits where it sits in the icebath banner, and the backdrop has the art size
	if exact := banner(t, Widest, night); len(exact[0]) != Widest {
		t.Errorf("a window with the art width draws a backdrop %d cells across, want %d", len(exact[0]), Widest)
	}
	wide := Widest * mosaic.Sub
	box := onArt(image.Pt(markWidth, markHeight), Widest, Widest, Rows(Widest))
	if box.Dx() != wide/2 || box.Min.X != int(float64(wide)*markLeft+0.5) {
		t.Errorf("the wordmark box is %v in a banner with the window width, want half the banner width from the left margin", box)
	}
	// A window without room for a readable wordmark writes the name into the art
	narrow := banner(t, Least, night)
	cols = Least
	x, y := int(float64(cols)*markLeft+0.5)+1, int(float64(Rows(cols))*nameTop+0.5)
	if len(narrow[0]) != Least || narrow[y][x].Glyph != "i" {
		t.Errorf("a window too narrow for the wordmark holds %+v where the name starts, in a backdrop %d cells across", narrow[y][x],
			len(narrow[0]))
	}
}

func TestLogoOfIcebathWithNoArtIsTheWordmarkWhereItHasRoom(t *testing.T) {
	put(t, None, every(false)...)
	for _, room := range [][2]int{{200, 60}, {100, 40}, {200, 10}} {
		back, err := Draw(room[0], room[1], night)
		if err != nil {
			t.Fatal(err)
		}
		if back.Corner || back.Named || len(back.Cells) == 0 || len(back.Cells[0]) != logoWidest {
			t.Errorf("a window of %v with no art draws %d logo rows, the name: %v, want only the wordmark, %d cells across",
				room, len(back.Cells), back.Named, logoWidest)
		}
	}
	// Where the wordmark has no room, the logo is the stacked mark in the surface inks, at the maximum size that fits the room while its
	// letters stay readable
	for _, surface := range []color.RGBA{night, paper} {
		back, err := Draw(40, 12, surface)
		if err != nil || back.Corner || back.Named || len(back.Cells) < stackLeast || len(back.Cells) > 12 || len(back.Cells[0]) > 40 {
			t.Fatalf("a window of 40 by 12 with no art draws %d logo rows, the name: %v, %v, want only the stacked mark",
				len(back.Cells), back.Named, err)
		}
		// The letters and the stroke use the wordmark inks for the surface, with at least one cell close to each ink, within a few color steps
		letters, stroke := Inks(surface)
		near := func(a, b color.RGBA) bool {
			d := func(x, y uint8) int { return max(int(x)-int(y), int(y)-int(x)) }
			return a.A != 0 && d(a.R, b.R) <= 8 && d(a.G, b.G) <= 8 && d(a.B, b.B) <= 8
		}
		inked, struck := false, false
		for _, row := range back.Cells {
			for _, cell := range row {
				inked = inked || near(cell.Fg, letters) || near(cell.Bg, letters)
				struck = struck || near(cell.Fg, stroke) || near(cell.Bg, stroke)
			}
		}
		if !inked || !struck {
			t.Errorf("the stacked mark on %v has the letter ink: %v, the stroke ink: %v, want both", surface, inked, struck)
		}
	}
	for _, room := range [][2]int{{20, 6}, {200, 2}} {
		if back, err := Draw(room[0], room[1], night); err != nil || back.Cells != nil || !back.Named {
			t.Errorf("a window of %v with no art draws %d rows, the name alone: %v, %v, want the name alone", room, len(back.Cells),
				back.Named, err)
		}
	}
}

func TestPictureOfAFileIsDrawnAsLargeAsItsWindowAllows(t *testing.T) {
	put(t, painted(t, "art.png", 64, 32, color.NRGBA(red)), every(false)...)
	for _, tc := range []struct {
		w, room, art, rows int
		mark               bool
		what               string
	}{
		{w: 200, room: 60, art: Widest, rows: 40, mark: true, what: "a large window"},
		{w: 100, room: 40, art: 100, rows: 25, what: "a medium window"},
		{w: 100, room: 20, art: 80, rows: 20, mark: true, what: "a medium window short of rows, with room on the left side of the art"},
		{w: 40, room: 12, art: 40, rows: 10, what: "a small window"},
	} {
		back, err := Draw(tc.w, tc.room, night)
		if err != nil {
			t.Fatal(err)
		}
		if !back.Corner || len(back.Cells) != tc.rows || len(back.Cells[0]) < tc.art || len(back.Cells[0]) > tc.w {
			t.Fatalf("%s draws the picture as %d rows of %d cells in its corner: %v, want %d rows of %d or more there", tc.what,
				len(back.Cells), len(back.Cells[0]), back.Corner, tc.rows, tc.art)
		}
		if last := back.Cells[tc.rows-1]; !near(last[len(last)-1].Bg, red) {
			t.Errorf("%s does not draw the picture into its corner", tc.what)
		}
		// The icebath wordmark sits on the art wherever the window has room for the wordmark. Without that room, the icebath name is written
		// on the picture
		if tc.mark {
			if all(back.Cells, red) {
				t.Errorf("%s draws the picture with no logo, want the wordmark", tc.what)
			}
			continue
		}
		if len(back.Cells[0]) != tc.art || !all(back.Cells, red) {
			t.Errorf("%s draws more than the picture with the name on it", tc.what)
		}
		letters, _ := Inks(night)
		x, y := int(float64(tc.art)*markLeft+0.5)+1, int(float64(tc.rows)*nameTop+0.5)
		if got := back.Cells[y][x]; got.Glyph != "i" || got.Fg != letters || !near(got.Bg, red) {
			t.Errorf("%s has %+v where the name starts, want its first letter in %v on the picture color", tc.what, got, letters)
		}
	}
}

func TestEachSizeHasPicturesOfItsOwn(t *testing.T) {
	put(t, painted(t, "large.png", 64, 32, color.NRGBA(red)), Slot{Size: Large})
	put(t, painted(t, "medium.png", 64, 32, color.NRGBA(blue)), Slot{Size: Medium})
	large, err := Draw(200, 60, night)
	if err != nil {
		t.Fatal(err)
	}
	if last := large.Cells[len(large.Cells)-1]; !near(last[len(last)-1].Bg, red) {
		t.Error("a large window does not draw the art of large windows")
	}
	medium, err := Draw(100, 40, night)
	if err != nil {
		t.Fatal(err)
	}
	if !all(medium.Cells, blue) {
		t.Error("a medium window does not draw the art of medium windows")
	}
	// Small windows keep the default art, None, so no art goes into the corner and the art from the other sizes is not drawn. Only the
	// icebath logo for small windows, its stacked mark, appears in the middle
	small, err := Draw(40, 12, night)
	if err != nil {
		t.Fatal(err)
	}
	other := false
	for _, row := range small.Cells {
		for _, cell := range row {
			other = other || near(cell.Fg, red) || near(cell.Bg, red) || near(cell.Fg, blue) || near(cell.Bg, blue)
		}
	}
	if small.Corner || other {
		t.Error("a small window draws art, though none was put for small windows")
	}
	if small.Cells == nil || small.Named {
		t.Errorf("a small window draws %d rows, the name alone: %v, want icebath's stacked mark", len(small.Cells), small.Named)
	}
}

func TestArtOfIcebathPutForSmallWindowsIsDrawnSmall(t *testing.T) {
	put(t, Own, Slot{Size: Small})
	back, err := Draw(40, 12, night)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Corner || len(back.Cells) != Rows(40) || len(back.Cells[0]) != 40 {
		t.Fatalf("a small window draws icebath's art as %d rows in its corner: %v, want %d rows of 40 cells there", len(back.Cells),
			back.Corner, Rows(40))
	}
	if back.Cells[len(back.Cells)-1][39].Clear() {
		t.Error("icebath's art drawn small leaves its bottom edge clear, where the tub runs off it")
	}
}

func TestLogoOfAFileStandsOnTheArtAndAloneWhereThereIsNone(t *testing.T) {
	// A logo with no clear margin, twice as wide as it is tall
	put(t, painted(t, "logo.png", 80, 40, color.NRGBA(blue)), every(true)...)
	cells := banner(t, Widest, night)
	at := onArt(image.Pt(80, 40), Widest, Widest, Rows(Widest))
	box := image.Rect(at.Min.X/mosaic.Sub+1, at.Min.Y/mosaic.Sub+1, at.Max.X/mosaic.Sub-1, at.Max.Y/mosaic.Sub-1)
	if box.Dx() < 10 || box.Dy() < 4 {
		t.Fatalf("the logo box is %v in the banner, too small to see", box)
	}
	for cy := box.Min.Y; cy < box.Max.Y; cy++ {
		for cx := box.Min.X; cx < box.Max.X; cx++ {
			if got := cells[cy][cx]; !near(got.Bg, blue) || got.Glyph != " " {
				t.Fatalf("the banner has %+v at %d,%d, inside the logo box, want the logo color", got, cx, cy)
			}
		}
	}
	if bottom := at.Max.Y / mosaic.Sub; bottom > Rows(Widest) {
		t.Errorf("the logo reaches row %d in a banner %d rows tall", bottom, Rows(Widest))
	}
	// A small window has no art by default, so the logo stands alone, in its middle
	alone, err := Draw(40, 12, night)
	if err != nil {
		t.Fatal(err)
	}
	if alone.Corner || alone.Named || len(alone.Cells) != 10 || len(alone.Cells[0]) != 40 || !all(alone.Cells, blue) {
		t.Errorf("a small window draws the logo as %d rows in its corner: %v, want 10 logo rows of 40 cells in its middle",
			len(alone.Cells), alone.Corner)
	}
}

func TestFileThatIsNoPictureShowsNothing(t *testing.T) {
	words := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(words, []byte("no picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone.png")
	slot := Slot{Size: Medium}
	for path, why := range map[string]string{words: "is not a PNG, JPEG, GIF or WebP picture", gone: "there is no file"} {
		if err := Probe(path); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("Probe gives the file %s the error %v, want an error with the text %s", path, err, why)
		}
		put(t, path, slot)
		if err := Check(slot); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("Check gives the file %s put as art the error %v, want an error with the text %s", path, err, why)
		}
		// No art is drawn, so icebath's logo stands alone
		if back, err := Draw(Least, Rows(Least), night); err != nil || back.Corner || len(back.Cells) == 0 {
			t.Errorf("with the file %s put as art the window draws %d rows in its corner: %v, %v, want the logo alone", path,
				len(back.Cells), back.Corner, err)
		}
	}
	if err := Probe(painted(t, "art.png", 4, 4, color.NRGBA(red))); err != nil {
		t.Errorf("Probe gives a valid picture an error: %v", err)
	}
	if err := Check(Slot{Logo: true, Size: Large}); err != nil {
		t.Errorf("Check gives the icebath logo an error: %v", err)
	}
}

func TestPuttingAPictureLetsGoOfWhatWasDrawn(t *testing.T) {
	banner(t, Least, night)
	before := Serial()
	path := painted(t, "art.png", 64, 32, color.NRGBA(red))
	put(t, path, Slot{Size: Medium})
	if Serial() == before {
		t.Error("putting a picture left the Put count unchanged")
	}
	if _, ok := Drawn(Least, Rows(Least), night); ok {
		t.Error("a backdrop is reported as drawn before its new picture was read")
	}
	if back, err := Draw(Least, Rows(Least), night); err != nil || !all(back.Cells, red) {
		t.Errorf("the backdrop drawn after a picture was put does not show that picture: %v", err)
	}
	// The picture changed in its file shows once it is put again
	other := painted(t, "art.png", 64, 32, color.NRGBA(blue))
	data, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	Put(Slot{Size: Medium}, path)
	if back, err := Draw(Least, Rows(Least), night); err != nil || !all(back.Cells, blue) {
		t.Errorf("the backdrop drawn after the picture was put again does not show the current file: %v", err)
	}
}

func TestPictureFitsTheBoxItIsGiven(t *testing.T) {
	for _, tc := range []struct {
		size                     image.Point
		cols, rows, across, down int
	}{
		{size: image.Pt(64, 32), cols: 100, rows: 40, across: 100, down: 25},
		{size: image.Pt(64, 32), cols: 100, rows: 20, across: 80, down: 20},
		{size: image.Pt(32, 64), cols: 100, rows: 20, across: 20, down: 20},
		{size: image.Pt(400, 10), cols: 40, rows: 5, across: 40, down: 1},
		{size: image.Pt(10, 4000), cols: 40, rows: 5},
		{size: image.Pt(0, 10), cols: 40, rows: 5},
	} {
		if across, down := fit(tc.size, tc.cols, tc.rows); across != tc.across || down != tc.down {
			t.Errorf("a picture of %v in a box of %d by %d is drawn %d by %d, want %d by %d", tc.size, tc.cols, tc.rows, across, down,
				tc.across, tc.down)
		}
	}
}
