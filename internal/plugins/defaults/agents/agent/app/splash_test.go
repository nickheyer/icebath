package app

import (
	"image/color"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/pictures/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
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
		t.Errorf("inked(blank) = %q, want %q", got, " ")
	}
}

// tall builds a multi-row single-column mosaic banner for rise tests.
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
		t.Fatal("splash should be playing and drawn after show(0)")
	}
	frames := 0
	for ; s.playing && frames < 2000; frames++ {
		s.step(1.0 / 60)
	}
	if s.playing {
		t.Fatal("splash never settled")
	}
	if frames > 120 {
		t.Errorf("splash settled in %d frames, want <= 120 (within 2s)", frames)
	}
	if s.bands != riseBands {
		t.Errorf("settled bands = %d, want %d", s.bands, riseBands)
	}
	if s.step(1.0 / 60) {
		t.Error("step reported change after settling")
	}
	s.show(0)
	if s.playing {
		t.Error("show(0) replayed splash for same epoch")
	}
	s.show(1)
	if !s.playing {
		t.Error("show(1) did not start splash for new epoch")
	}
}

func TestChatIsDrawnAgainOnlyAsABandOfTheSplashComes(t *testing.T) {
	var s splash
	look := theme.Taro()
	cells := tall(24)
	s.show(0)
	// Track the last output and update count per row.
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
			t.Fatalf("row %d = %q before splash rise started", row, line)
		}
	}
	for frames := 0; s.playing && frames < 2000; frames++ {
		if !s.step(1.0 / 60) {
			continue
		}
		before := slices.Clone(shown)
		take()
		// Rows reveal bottom-up and remain immutable once shown.
		first := slices.IndexFunc(shown, func(line string) bool { return line != "" })
		if first < 0 {
			t.Fatal("splash reported a new band, but all rows are empty")
		}
		for row := range shown {
			if row >= first && shown[row] == "" {
				t.Fatalf("row %d is empty below visible row %d", row, first)
			}
			if before[row] != "" && shown[row] != before[row] {
				t.Fatalf("row %d changed from %q to %q after reveal", row, before[row], shown[row])
			}
		}
	}
	if draws > riseBands+1 {
		t.Errorf("draws = %d, want <= %d (one per band plus initial)", draws, riseBands+1)
	}
	for row, times := range sent {
		if times != 1 {
			t.Errorf("row %d sent %d times, want 1", row, times)
		}
	}
}

func TestSplashStopsOnceItIsDrawnNoMore(t *testing.T) {
	var s splash
	s.show(0)
	s.drawn = false
	if s.step(1.0/60) || s.playing {
		t.Error("splash kept playing after drawn became false")
	}
}

func TestSplashRestsAtOnceWithMotionOff(t *testing.T) {
	var s splash
	s.show(0)
	if !s.step(0) || s.playing {
		t.Fatal("step(0) did not immediately settle splash")
	}
	for row := range 10 {
		if !s.risen(row, 10) {
			t.Errorf("row %d not risen after splash settled", row)
		}
	}
}

func TestBannerIsDrawnOnceForTheSizeAWindowComesToRestAt(t *testing.T) {
	// Use a dedicated surface color so cached banners are isolated to this test.
	look := theme.Taro()
	look.Surface = color.RGBA{R: 0x07, G: 0x13, B: 0x29, A: 0xff}
	told := make(chan tea.Msg, 16)
	c := &chat{kit: &tui.Kit{Env: &cards.Env{Ctx: t.Context(), Send: func(msg tea.Msg) { told <- msg }}}}
	s := &c.intro
	// Simulate transient resize steps before settling at the final width.
	sizes := []int{96, 104, 118}
	for _, w := range sizes {
		if cells, _, _ := s.picture(c, look, w, 60); cells != nil {
			t.Fatalf("unexpected banner at width %d before async render completed", w)
		}
	}
	select {
	case <-told:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for settled banner render")
	}
	select {
	case <-told:
		t.Fatal("received duplicate banner render for a single resize sequence")
	case <-time.After(4 * settle):
	}
	for _, w := range sizes[:len(sizes)-1] {
		if _, drawn := brand.Drawn(w, 60, look.Surface); drawn {
			t.Errorf("transient width %d was unexpectedly rendered and cached", w)
		}
	}
	rest := sizes[len(sizes)-1]
	if _, drawn := brand.Drawn(rest, 60, look.Surface); !drawn {
		t.Fatalf("settled width %d was not rendered and cached", rest)
	}
	// A second chat opening at the same size reuses the cached banner synchronously.
	other := &chat{kit: c.kit}
	cells, corner, pictured := other.intro.picture(other, look, rest, 60)
	if len(cells) == 0 || !corner || !pictured || len(cells[0]) != rest {
		t.Fatalf("cached banner at width %d returned %d rows, want cached image", rest, len(cells))
	}
	select {
	case <-told:
		t.Error("unexpected async render triggered for cached banner size")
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
		t.Error("settled rows were not cached in s.rest")
	}
	if moved := s.draw(look, cells, 12, 3, false); !strings.HasPrefix(moved[0], "   \x1b[") {
		t.Errorf("resized rows = %q, want 3-space left padding", moved)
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
				t.Errorf("space cell = %+v, want clear cell", cell)
			}
		case brand.Stroke:
			if cell.Fg != stroke || cell.Bg.A != 0 {
				t.Errorf("stroke cell = %+v, want fg %v with transparent bg", cell, stroke)
			}
		default:
			if cell.Fg != letters || cell.Bg.A != 0 {
				t.Errorf("letter cell %s = %+v, want fg %v with transparent bg", cell.Glyph, cell, letters)
			}
		}
	}
	if text.String() != brand.Name {
		t.Errorf("rendered name = %q, want %q", text.String(), brand.Name)
	}
	if again := s.named(look); &again[0] != &s.name[0] {
		t.Error("s.named(look) did not return cached slice for same theme")
	}
}

func TestNameInALookWithoutColorsUsesItsOwnMarks(t *testing.T) {
	if got := ansi.Strip(plainName(theme.Plain())); got != "i c e | b a t h" {
		t.Errorf("plainName = %q, want %q", got, "i c e | b a t h")
	}
}
