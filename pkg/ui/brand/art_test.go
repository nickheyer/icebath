package brand

import (
	"image/color"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/ui/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Text turns banner art markup into rows of cells with one width, in the colors that its tags give as #rrggbb or as a style part, with the
// ground color after the word "on". Text outside tags takes the style text color, a tag with no color word stays as text, blank edge rows
// are dropped, a wide glyph takes two cells and blank art returns nil
func TestBannerArtInTextIsCellsInTheColorsItsTagsName(t *testing.T) {
	look := theme.Taro()
	text, accent, surface := opaque(look.Text), opaque(look.Accent), opaque(look.Surface)
	red := color.RGBA{R: 0xff, A: 0xff}
	cells := Text("\n⠀⠀\n[accent]I[/] [#ff0000 on surface]B[/]\n[bold]x界\n\n", look)
	if len(cells) != 2 || len(cells[0]) != 9 || len(cells[1]) != 9 {
		t.Fatalf("%d rows with %v cells, want 2 rows with 9", len(cells), len(cells[0]))
	}
	want := []mosaic.Cell{{Glyph: "I", Fg: accent}, {Glyph: " "}, {Glyph: "B", Fg: red, Bg: surface}}
	for i, cell := range want {
		if cells[0][i] != cell {
			t.Errorf("cell %d of the first row is %+v, want %+v", i, cells[0][i], cell)
		}
	}
	if cells[0][3] != (mosaic.Cell{Glyph: " "}) {
		t.Errorf("the first row is not padded to the widest: %+v", cells[0][3])
	}
	row := ""
	for _, cell := range cells[1] {
		row += cell.Glyph
	}
	if row != "[bold]x界" || cells[1][0].Fg != text || cells[1][8] != (mosaic.Cell{}) {
		t.Errorf("the second row reads %q in %v, its last cell %+v, want the tag written as text and the wide glyph two cells", row,
			cells[1][0].Fg, cells[1][8])
	}
	if Text("\n  \n", look) != nil {
		t.Error("art of blanks gives cells")
	}
}
