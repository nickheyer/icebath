package brand

import (
	"image/color"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/pictures/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Verify Text parses banner markup tags, pads rows, preserves invalid tags, handles wide glyphs, and returns nil for blank input.
func TestBannerArtInTextIsCellsInTheColorsItsTagsName(t *testing.T) {
	look := theme.Taro()
	text, accent, surface := opaque(look.Text), opaque(look.Accent), opaque(look.Surface)
	red := color.RGBA{R: 0xff, A: 0xff}
	cells := Text("\n⠀⠀\n[accent]I[/] [#ff0000 on surface]B[/]\n[bold]x界\n\n", look)
	if len(cells) != 2 || len(cells[0]) != 9 || len(cells[1]) != 9 {
		t.Fatalf("got %d rows of %d cells, want 2 rows of 9", len(cells), len(cells[0]))
	}
	want := []mosaic.Cell{{Glyph: "I", Fg: accent}, {Glyph: " "}, {Glyph: "B", Fg: red, Bg: surface}}
	for i, cell := range want {
		if cells[0][i] != cell {
			t.Errorf("row 0 cell %d = %+v, want %+v", i, cells[0][i], cell)
		}
	}
	if cells[0][3] != (mosaic.Cell{Glyph: " "}) {
		t.Errorf("row 0 not padded to max width: %+v", cells[0][3])
	}
	row := ""
	for _, cell := range cells[1] {
		row += cell.Glyph
	}
	if row != "[bold]x界" || cells[1][0].Fg != text || cells[1][8] != (mosaic.Cell{}) {
		t.Errorf("row 1 = %q (fg %v, last cell %+v), want literal tag and 2-cell wide glyph", row,
			cells[1][0].Fg, cells[1][8])
	}
	if Text("\n  \n", look) != nil {
		t.Error("blank art returned non-nil cells")
	}
}
