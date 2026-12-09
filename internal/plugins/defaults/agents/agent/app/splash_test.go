package app

import (
	"image/color"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

var (
	red  = color.RGBA{R: 0xff, A: 0xff}
	blue = color.RGBA{B: 0xff, A: 0xff}
)

func TestRowIsWrittenWithItsColorsWhereTheyChange(t *testing.T) {
	row := []mosaic.Cell{
		{Glyph: " "}, {Glyph: "▀", Fg: red, Bg: blue}, {Glyph: "▄", Fg: red, Bg: blue},
		{Glyph: " ", Bg: blue}, {Glyph: " "}, {Glyph: "i", Fg: red},
	}
	want := " \x1b[38;2;255;0;0;48;2;0;0;255m▀▄\x1b[39m \x1b[m \x1b[38;2;255;0;0mi\x1b[m"
	if got := inked(row); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := inked(row[:1]); got != " " {
		t.Errorf("a blank row without colors is written %q, want a space with no colors", got)
	}
}

// Returns a banner with the given number of rows, each row a single picture cell
func tall(rows int) [][]mosaic.Cell {
	cells := make([][]mosaic.Cell, rows)
	for row := range cells {
		cells[row] = []mosaic.Cell{{Glyph: "▀", Fg: color.RGBA{R: uint8(row), A: 0xff}, Bg: blue}}
	}
	return cells
}

func TestSplashRisesOnceForEachSession(t *testing.T) {
	var s splash
	s.show(0)
	if !s.playing || !s.drawn {
		t.Fatal("the splash shown for a new session does not rise")
	}
	frames := 0
	for ; s.playing && frames < 2000; frames++ {
		s.step(1.0 / 60)
	}
	if s.playing {
		t.Fatal("the splash never comes to rest")
	}
	if frames > 120 {
		t.Errorf("the splash rises for %d frames, want it settled within two seconds", frames)
	}
	if s.bands != riseBands {
		t.Errorf("the splash rests with %d of its %d bands showing", s.bands, riseBands)
	}
	if s.step(1.0 / 60) {
		t.Error("a settled splash reports that its rows changed")
	}
	s.show(0)
	if s.playing {
		t.Error("the splash rises again for the session it rose for")
	}
	s.show(1)
	if !s.playing {
		t.Error("the splash does not rise for the next session")
	}
}

func TestChatIsDrawnAgainOnlyAsABandOfTheSplashComes(t *testing.T) {
	var s splash
	look := theme.Taro()
	cells := tall(24)
	s.show(0)
	// The last text sent to the terminal for each row, and the number of times each row was sent
	shown := make([]string, len(cells))
	sent := make([]int, len(cells))
	draws := 0
	take := func() {
		draws++
		for row, line := range s.draw(look, cells, 10, 9, true) {
			if line != shown[row] {
				shown[row] = line
				sent[row]++
			}
		}
	}
	take()
	for row, line := range shown {
		if line != "" {
			t.Fatalf("row %d shows %q before the splash has risen at all", row, line)
		}
	}
	for frames := 0; s.playing && frames < 2000; frames++ {
		if !s.step(1.0 / 60) {
			continue
		}
		before := slices.Clone(shown)
		take()
		// Rows arrive from the last row up, and a row that arrived stays unchanged
		first := slices.IndexFunc(shown, func(line string) bool { return line != "" })
		if first < 0 {
			t.Fatal("the splash reports a new band, but every row is empty")
		}
		for row := range shown {
			if row >= first && shown[row] == "" {
				t.Fatalf("row %d is empty under row %d, which shows", row, first)
			}
			if before[row] != "" && shown[row] != before[row] {
				t.Fatalf("row %d was drawn again as %q after it showed as %q", row, shown[row], before[row])
			}
		}
	}
	if draws > riseBands+1 {
		t.Errorf("the chat was drawn %d times for one rise, want once for each of its %d bands at most", draws, riseBands)
	}
	for row, times := range sent {
		if times != 1 {
			t.Errorf("row %d was sent to the terminal %d times, want once", row, times)
		}
	}
}

func TestSplashStopsOnceItIsDrawnNoMore(t *testing.T) {
	var s splash
	s.show(0)
	s.drawn = false
	if s.step(1.0/60) || s.playing {
		t.Error("a splash no longer drawn goes on rising")
	}
}

func TestSplashRestsAtOnceWithMotionOff(t *testing.T) {
	var s splash
	s.show(0)
	if !s.step(0) || s.playing {
		t.Fatal("a splash stepped by no time goes on rising")
	}
	for row := range 10 {
		if !s.risen(row, 10) {
			t.Errorf("row %d has not risen after the splash settled", row)
		}
	}
}

func TestBannerIsDrawnOnceForTheSizeAWindowComesToRestAt(t *testing.T) {
	// This test uses a surface that no other test uses for a banner, so the cached banners for that surface belong only to this test
	look := theme.Taro()
	look.Surface = color.RGBA{R: 0x07, G: 0x13, B: 0x29, A: 0xff}
	told := make(chan tea.Msg, 16)
	c := &chat{kit: &tui.Kit{Env: &cards.Env{Send: func(msg tea.Msg) { told <- msg }}}}
	s := &c.intro
	// The window passes through sizes on its way to the one it rests at
	sizes := []int{96, 104, 118}
	for _, w := range sizes {
		if cells, _, _ := s.picture(c, look, w, 60); cells != nil {
			t.Fatalf("a banner shows at %d cells across before any was drawn", w)
		}
	}
	select {
	case <-told:
	case <-time.After(30 * time.Second):
		t.Fatal("the banner for the size the window rests at never came")
	}
	select {
	case <-told:
		t.Fatal("the chat received more than one banner for one size change")
	case <-time.After(4 * settle):
	}
	for _, w := range sizes[:len(sizes)-1] {
		if _, drawn := brand.Drawn(w, 60, look.Surface); drawn {
			t.Errorf("a banner was drawn for %d cells across, a size the window only passed through", w)
		}
	}
	rest := sizes[len(sizes)-1]
	if _, drawn := brand.Drawn(rest, 60, look.Surface); !drawn {
		t.Fatalf("no banner was drawn for %d cells across, the size the window rests at", rest)
	}
	// A chat that opens at a size with a drawn banner takes the cached banner unchanged, without drawing or sending anything
	other := &chat{kit: c.kit}
	cells, corner, pictured := other.intro.picture(other, look, rest, 60)
	if len(cells) == 0 || !corner || !pictured || len(cells[0]) != rest {
		t.Fatalf("a chat opened at a size drawn before shows %d banner rows, want the cached banner", len(cells))
	}
	select {
	case <-told:
		t.Error("a cached banner reached the chat as if it had been drawn")
	case <-time.After(4 * settle):
	}
}

func TestRowsAtRestAreDrawnOnceAndPlacedInTheWindow(t *testing.T) {
	var s splash
	look := theme.Taro()
	cells := [][]mosaic.Cell{{{Glyph: "▀", Fg: red, Bg: blue}}, {{Glyph: " ", Bg: red}}}
	lines := s.draw(look, cells, 10, 9, false)
	want := []string{"         \x1b[38;2;255;0;0;48;2;0;0;255m▀\x1b[m", "         \x1b[48;2;255;0;0m \x1b[m"}
	if lines[0] != want[0] || lines[1] != want[1] {
		t.Fatalf("got %q, want %q", lines, want)
	}
	if s.rest[0] != lines[0] || s.rest[1] != lines[1] {
		t.Error("the settled rows are not cached")
	}
	if moved := s.draw(look, cells, 12, 3, false); !strings.HasPrefix(moved[0], "   \x1b[") {
		t.Errorf("the rows in a window with another width are %q, want them placed again", moved)
	}
}

func TestNameAloneIsWrittenInTheInksOfTheSurface(t *testing.T) {
	var s splash
	look := theme.Taro()
	letters, stroke := brand.Inks(look.Surface)
	row := s.named(look)[0]
	var text strings.Builder
	for _, cell := range row {
		text.WriteString(cell.Glyph)
		switch cell.Glyph {
		case " ":
			if !cell.Clear() {
				t.Errorf("a space in the name has %+v, want a clear cell", cell)
			}
		case brand.Stroke:
			if cell.Fg != stroke || cell.Bg.A != 0 {
				t.Errorf("the stroke is %+v, want it in %v on the surface", cell, stroke)
			}
		default:
			if cell.Fg != letters || cell.Bg.A != 0 {
				t.Errorf("the letter %s is %+v, want it in %v on the surface", cell.Glyph, cell, letters)
			}
		}
	}
	if text.String() != brand.Name {
		t.Errorf("the name is written %q, want %q", text.String(), brand.Name)
	}
	if again := s.named(look); &again[0] != &s.name[0] {
		t.Error("the name is made again for the look it was made in")
	}
}

func TestNameInALookWithoutColorsUsesItsOwnMarks(t *testing.T) {
	if got := ansi.Strip(plainName(theme.Plain())); got != "i c e | b a t h" {
		t.Errorf("the name is written %q, want it with the look's own separator", got)
	}
}
