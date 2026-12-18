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
	"github.com/nickheyer/icebath/v2/pkg/pictures/mosaic"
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
		t.Errorf("art dimensions = %dx%d, want %dx%d", config.Width, config.Height, artWidth, artHeight)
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
			t.Errorf("Fit(%d, %d) = %dx%d, want %dx%d", tc.cols, tc.rows, across, down, tc.across, tc.down)
		}
	}
}

// inksOf computes mean colors for opaque wordmark pixels grouped by proximity to letters and stroke.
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
			t.Fatalf("wordmark missing pixels for ink %d", which)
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
			t.Errorf("wordmark %s inks = (%v, %v), want (%v, %v)", tc.name, letters, stroke, tc.letters, tc.stroke)
		}
	}
}

func TestSurfaceTakesTheInksThatStandOutOnIt(t *testing.T) {
	if letters, stroke := Inks(night); letters != paleLetters || stroke != paleStroke {
		t.Errorf("Inks(night) = (%v, %v), want pale inks", letters, stroke)
	}
	if letters, stroke := Inks(paper); letters != darkLetters || stroke != darkStroke {
		t.Errorf("Inks(paper) = (%v, %v), want dark inks", letters, stroke)
	}
}

// filled counts non-clear cells within box.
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

// markCells returns the wordmark cell bounds in a banner cols cells wide with 1-cell horizontal padding.
func markCells(cols int) image.Rectangle {
	box := onArt(image.Pt(markWidth, markHeight), cols, cols, Rows(cols))
	return image.Rect(box.Min.X/mosaic.Sub-1, box.Min.Y/mosaic.Sub, (box.Max.X-1)/mosaic.Sub+2, (box.Max.Y-1)/mosaic.Sub+1)
}

// banner renders the built-in banner over surface at exact banner dimensions.
func banner(t *testing.T, cols int, surface color.RGBA) [][]mosaic.Cell {
	t.Helper()
	back, err := Draw(cols, Rows(cols), surface)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Corner {
		t.Fatalf("banner(%d) Corner = false, want true", cols)
	}
	return back.Cells
}

// named composes built-in art with the text name fallback.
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
			t.Fatalf("banner(%d) size = %dx%d, want %dx%d", cols, len(cells[0]), len(cells), cols, rows)
		}
		if cells[rows-1][cols-1].Clear() || cells[rows-1][cols/2].Clear() {
			t.Errorf("banner(%d) bottom edge has clear cells", cols)
		}
		if !cells[0][0].Clear() {
			t.Errorf("banner(%d) top-left cell = %+v, want clear", cols, cells[0][0])
		}
		// Art leaves the wordmark area open except for the text fallback, while the full banner fills it with the wordmark.
		box := markCells(cols)
		if n := filled(bare, box); n > len([]rune(Name)) {
			t.Errorf("art(%d) filled %d cells in wordmark box, want <= %d", cols, n, len([]rune(Name)))
		}
		if n := filled(cells, box); n < cols/2 {
			t.Errorf("banner(%d) filled %d wordmark cells, want >= %d", cols, n, cols/2)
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
				t.Fatalf("banner(%d) name rune %d = %+v, want %+v", cols, i, got, want)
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
		t.Errorf("light-surface banner dark wordmark cells = %d, want >= %d", dark, Marked/4)
	}
}

func TestSameBannerIsDrawnOnce(t *testing.T) {
	first, again, other := banner(t, Least, night), banner(t, Least, night), banner(t, Least, paper)
	if &first[0] != &again[0] {
		t.Error("identical Draw calls returned different cell slices")
	}
	if &first[0] == &other[0] {
		t.Error("different surfaces returned identical cell slice")
	}
	// Extra vertical room fitting the same banner reuses the cached slice.
	wider, ok := Drawn(Least, Rows(Least)+1, night)
	if !ok || &wider.Cells[0] != &first[0] {
		t.Error("extra row did not reuse cached banner")
	}
}

// painted writes a solid w by h PNG to a temp directory and returns its path.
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

// put assigns picture to slots for the duration of the test.
func put(t *testing.T, picture string, slots ...Slot) {
	t.Helper()
	for _, slot := range slots {
		Put(slot, picture)
		t.Cleanup(func() { Put(slot, Default(slot)) })
	}
}

// every returns all art or logo slots across sizes.
func every(logo bool) []Slot {
	var slots []Slot
	for _, size := range Sizes() {
		slots = append(slots, Slot{Logo: logo, Size: size})
	}
	return slots
}

// near reports whether two colors match in alpha and within 2 per channel (linear scaling tolerance).
func near(a, b color.RGBA) bool {
	off := func(x, y uint8) bool { return max(x, y)-min(x, y) > 2 }
	return a.A == b.A && !off(a.R, b.R) && !off(a.G, b.G) && !off(a.B, b.B)
}

// all reports whether every cell displays ink as its background or visible foreground color.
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
			t.Errorf("size %d defaults = (%q, %q), want Own (None for Small art)", size, art, logo)
		}
		held.mu.Lock()
		put := held.put
		held.mu.Unlock()
		if put[0][size] != art || put[1][size] != logo {
			t.Errorf("size %d slots start at (%q, %q), want the defaults (%q, %q)", size, put[0][size], put[1][size], art, logo)
		}
	}
	// Small windows show the stacked logo; tiny windows fall back to text.
	back, err := Draw(40, 12, night)
	if err != nil || back.Cells == nil || back.Named || back.Corner || len(back.Cells) > 12 || len(back.Cells[0]) > 40 {
		t.Errorf("small window Draw = %d rows, named=%v, corner=%v, err=%v; want centered stacked mark",
			len(back.Cells), back.Named, back.Corner, err)
	}
	if back, err := Draw(20, 6, night); err != nil || back.Cells != nil || !back.Named {
		t.Errorf("tiny window Draw = %d rows, named=%v, err=%v; want text fallback", len(back.Cells), back.Named, err)
	}
	if !Mark(40, 12) || !Mark(200, 60) {
		t.Error("default logo Mark() = false, want true")
	}
}

func TestPictureWithNoneShowsNothing(t *testing.T) {
	put(t, None, every(true)...)
	if back, ok := Drawn(40, 12, night); !ok || back.Cells != nil || back.Named {
		t.Errorf("small window with None = %d rows, named=%v, want empty", len(back.Cells), back.Named)
	}
	if Mark(40, 12) {
		t.Error("Mark() = true with logo set to None")
	}
	// Art renders without a logo.
	bare := banner(t, Least, night)
	cols := Least
	x, y := int(float64(cols)*markLeft+0.5)+1, int(float64(Rows(cols))*nameTop+0.5)
	if !bare[y][x].Clear() {
		t.Errorf("art without logo has non-clear cell %+v at text position", bare[y][x])
	}
	put(t, None, every(false)...)
	if back, err := Draw(200, 60, night); err != nil || back.Cells != nil || back.Named || back.Corner {
		t.Errorf("large window with None = %d rows, named=%v, corner=%v, err=%v; want empty", len(back.Cells), back.Named, back.Corner, err)
	}
}

func TestWordmarksAreAsWideForTheirHeightAsTheRoomForOneIsToldBy(t *testing.T) {
	for _, surface := range []color.RGBA{night, paper} {
		_, mark, err := artwork(surface, true)
		if err != nil {
			t.Fatal(err)
		}
		got, want := float64(mark.Bounds().Dx())/float64(mark.Bounds().Dy()), float64(markWidth)/float64(markHeight)
		if got < want*0.98 || got > want*1.02 {
			t.Errorf("wordmark aspect ratio = %.2f (%v), want %.2f", got, mark.Bounds().Size(), want)
		}
	}
}

// leftOf counts non-clear cells in columns [0, x).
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

// Verify logo sizing follows window width rather than banner art width when rows constrain art height.
func TestLogoIsSizedByTheRoomOfTheWindowNotByTheArt(t *testing.T) {
	back, err := Draw(180, 20, night)
	if err != nil {
		t.Fatal(err)
	}
	art, _ := Fit(180, 20)
	if art >= Marked || !back.Corner || len(back.Cells) != 20 {
		t.Fatalf("Draw(180, 20) art=%d, rows=%d, corner=%v", art, len(back.Cells), back.Corner)
	}
	cols := len(back.Cells[0])
	if cols <= art || cols > 180 {
		t.Fatalf("backdrop width = %d with art width %d in 180-col window, want logo extending left", cols, art)
	}
	if n := leftOf(back.Cells, cols-art); n < 5 {
		t.Errorf("wordmark cells left of art = %d, want >= 5", n)
	}
	// When window width equals art width, wordmark stays inside the banner bounds.
	if exact := banner(t, Widest, night); len(exact[0]) != Widest {
		t.Errorf("exact-width banner cols = %d, want %d", len(exact[0]), Widest)
	}
	wide := Widest * mosaic.Sub
	box := onArt(image.Pt(markWidth, markHeight), Widest, Widest, Rows(Widest))
	if box.Dx() != wide/2 || box.Min.X != int(float64(wide)*markLeft+0.5) {
		t.Errorf("wordmark box = %v, want width %d at x=%d", box, wide/2, int(float64(wide)*markLeft+0.5))
	}
	// Narrow windows without wordmark room fall back to text in the art.
	narrow := banner(t, Least, night)
	cols = Least
	x, y := int(float64(cols)*markLeft+0.5)+1, int(float64(Rows(cols))*nameTop+0.5)
	if len(narrow[0]) != Least || narrow[y][x].Glyph != "i" {
		t.Errorf("narrow banner at name start = %+v (cols=%d), want 'i'", narrow[y][x], len(narrow[0]))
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
			t.Errorf("Draw(%v) without art = %d rows, named=%v, want wordmark %d cols wide",
				room, len(back.Cells), back.Named, logoWidest)
		}
	}
	// Without wordmark width, fall back to the stacked mark recolored to surface inks.
	for _, surface := range []color.RGBA{night, paper} {
		back, err := Draw(40, 12, surface)
		if err != nil || back.Corner || back.Named || len(back.Cells) < stackLeast || len(back.Cells) > 12 || len(back.Cells[0]) > 40 {
			t.Fatalf("Draw(40, 12) without art = %d rows, named=%v, err=%v; want stacked mark",
				len(back.Cells), back.Named, err)
		}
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
			t.Errorf("stacked mark on %v missing inks: letter=%v, stroke=%v", surface, inked, struck)
		}
	}
	for _, room := range [][2]int{{20, 6}, {200, 2}} {
		if back, err := Draw(room[0], room[1], night); err != nil || back.Cells != nil || !back.Named {
			t.Errorf("Draw(%v) without art = %d rows, named=%v, err=%v; want text fallback", room, len(back.Cells),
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
		{w: 200, room: 60, art: Widest, rows: 40, mark: true, what: "large window"},
		{w: 100, room: 40, art: 100, rows: 25, what: "medium window"},
		{w: 100, room: 20, art: 80, rows: 20, mark: true, what: "short medium window with left space"},
		{w: 40, room: 12, art: 40, rows: 10, what: "small window"},
	} {
		back, err := Draw(tc.w, tc.room, night)
		if err != nil {
			t.Fatal(err)
		}
		if !back.Corner || len(back.Cells) != tc.rows || len(back.Cells[0]) < tc.art || len(back.Cells[0]) > tc.w {
			t.Fatalf("%s: got %dx%d (corner=%v), want >= %d cols and %d rows", tc.what,
				len(back.Cells[0]), len(back.Cells), back.Corner, tc.art, tc.rows)
		}
		if last := back.Cells[tc.rows-1]; !near(last[len(last)-1].Bg, red) {
			t.Errorf("%s: bottom-right cell missing art color", tc.what)
		}
		// Render wordmark if space allows, otherwise overlay text name on art.
		if tc.mark {
			if all(back.Cells, red) {
				t.Errorf("%s: missing wordmark overlay", tc.what)
			}
			continue
		}
		if len(back.Cells[0]) != tc.art || !all(back.Cells, red) {
			t.Errorf("%s: unexpected dimensions or colors for art with text fallback", tc.what)
		}
		letters, _ := Inks(night)
		x, y := int(float64(tc.art)*markLeft+0.5)+1, int(float64(tc.rows)*nameTop+0.5)
		if got := back.Cells[y][x]; got.Glyph != "i" || got.Fg != letters || !near(got.Bg, red) {
			t.Errorf("%s: name start cell = %+v, want 'i' in %v on art color", tc.what, got, letters)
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
		t.Error("large window did not render Large slot art")
	}
	medium, err := Draw(100, 40, night)
	if err != nil {
		t.Fatal(err)
	}
	if !all(medium.Cells, blue) {
		t.Error("medium window did not render Medium slot art")
	}
	// Small keeps default None art and shows only the centered stacked mark.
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
		t.Error("small window rendered art despite Small slot being None")
	}
	if small.Cells == nil || small.Named {
		t.Errorf("small window = %d rows, named=%v, want stacked mark", len(small.Cells), small.Named)
	}
}

func TestArtOfIcebathPutForSmallWindowsIsDrawnSmall(t *testing.T) {
	put(t, Own, Slot{Size: Small})
	back, err := Draw(40, 12, night)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Corner || len(back.Cells) != Rows(40) || len(back.Cells[0]) != 40 {
		t.Fatalf("small window Draw = %dx%d (corner=%v), want 40x%d", len(back.Cells[0]), len(back.Cells),
			back.Corner, Rows(40))
	}
	if back.Cells[len(back.Cells)-1][39].Clear() {
		t.Error("small built-in art bottom-right cell is clear")
	}
}

func TestLogoOfAFileStandsOnTheArtAndAloneWhereThereIsNone(t *testing.T) {
	// Solid opaque logo with 2:1 aspect ratio.
	put(t, painted(t, "logo.png", 80, 40, color.NRGBA(blue)), every(true)...)
	cells := banner(t, Widest, night)
	at := onArt(image.Pt(80, 40), Widest, Widest, Rows(Widest))
	box := image.Rect(at.Min.X/mosaic.Sub+1, at.Min.Y/mosaic.Sub+1, at.Max.X/mosaic.Sub-1, at.Max.Y/mosaic.Sub-1)
	if box.Dx() < 10 || box.Dy() < 4 {
		t.Fatalf("logo box %v is too small", box)
	}
	for cy := box.Min.Y; cy < box.Max.Y; cy++ {
		for cx := box.Min.X; cx < box.Max.X; cx++ {
			if got := cells[cy][cx]; !near(got.Bg, blue) || got.Glyph != " " {
				t.Fatalf("banner(%d,%d) = %+v, want solid logo color", cx, cy, got)
			}
		}
	}
	if bottom := at.Max.Y / mosaic.Sub; bottom > Rows(Widest) {
		t.Errorf("logo bottom row %d exceeds banner height %d", bottom, Rows(Widest))
	}
	// Without art, small windows center the custom logo.
	alone, err := Draw(40, 12, night)
	if err != nil {
		t.Fatal(err)
	}
	if alone.Corner || alone.Named || len(alone.Cells) != 10 || len(alone.Cells[0]) != 40 || !all(alone.Cells, blue) {
		t.Errorf("small window custom logo = %dx%d (corner=%v), want 40x10 centered",
			len(alone.Cells[0]), len(alone.Cells), alone.Corner)
	}
}

func TestFileThatIsNoPictureShowsNothing(t *testing.T) {
	words := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(words, []byte("no picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone.png")
	slot := Slot{Size: Medium}
	for path, why := range map[string]string{words: "is not a PNG, JPEG, GIF, WebP, BMP, TIFF, ICO, AVIF or HEIC image", gone: "file not found"} {
		if err := Probe(path); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("Probe(%s) err = %v, want substring %q", path, err, why)
		}
		put(t, path, slot)
		if err := Check(slot); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("Check(slot) for %s err = %v, want substring %q", path, err, why)
		}
		// Invalid art falls back to logo only.
		if back, err := Draw(Least, Rows(Least), night); err != nil || back.Corner || len(back.Cells) == 0 {
			t.Errorf("invalid art %s Draw = %d rows, corner=%v, err=%v; want centered logo", path,
				len(back.Cells), back.Corner, err)
		}
	}
	if err := Probe(painted(t, "art.png", 4, 4, color.NRGBA(red))); err != nil {
		t.Errorf("Probe valid PNG failed: %v", err)
	}
	if err := Check(Slot{Logo: true, Size: Large}); err != nil {
		t.Errorf("Check built-in logo failed: %v", err)
	}
}

func TestPuttingAPictureLetsGoOfWhatWasDrawn(t *testing.T) {
	banner(t, Least, night)
	before := Serial()
	path := painted(t, "art.png", 64, 32, color.NRGBA(red))
	put(t, path, Slot{Size: Medium})
	if Serial() == before {
		t.Error("Put did not increment Serial")
	}
	if _, ok := Drawn(Least, Rows(Least), night); ok {
		t.Error("Drawn returned stale cached backdrop after Put")
	}
	if back, err := Draw(Least, Rows(Least), night); err != nil || !all(back.Cells, red) {
		t.Errorf("Draw after Put did not render new image: err=%v", err)
	}
	// Overwriting the file and re-calling Put invalidates the decoded image cache.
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
		t.Errorf("Draw after file overwrite and Put did not render updated image: err=%v", err)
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
			t.Errorf("fit(%v, %d, %d) = %dx%d, want %dx%d", tc.size, tc.cols, tc.rows, across, down,
				tc.across, tc.down)
		}
	}
}
