package theme

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// A style file sets marks by their names over those of its base, says its words and carries its banner art. A mark of no style, or of the
// wrong kind, refuses the file
func TestAStyleFileBringsItsMarksWordsAndArt(t *testing.T) {
	file := `
name: Frost
base: taro
glyphs:
  prompt: "❯"
  tool_prefix_is_no_mark_but: x
`
	if _, err := Parse("frost", []byte(file)); err == nil || !strings.Contains(err.Error(), "tool_prefix_is_no_mark_but") {
		t.Fatalf("a mark of no style was taken: %v", err)
	}
	file = `
name: Frost
base: taro
glyphs:
  prompt: "❯"
  Heavy_Tick: "╬"
  spinner: ["◐", "◓", "◑", "◒"]
  ramp: "abcdefgh"
brand:
  welcome: "  Cold water, clear head.  "
  goodbye: Stay cold.
banner:
  logo: |
    [accent]ICE[/] [#ff0000]|[/] BATH
  hero: |

    [on surface]ICE[/]

`
	look, err := Parse("frost", []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	base, _ := Named("taro")
	if look.Glyphs.Prompt != "❯" || look.Glyphs.HeavyTick != "╬" || look.Glyphs.Tool != base.Glyphs.Tool {
		t.Errorf("marks prompt %q, heavy tick %q, tool %q, want ❯, ╬ and the base's %q", look.Glyphs.Prompt, look.Glyphs.HeavyTick,
			look.Glyphs.Tool, base.Glyphs.Tool)
	}
	if !slices.Equal(look.Glyphs.Spinner, []string{"◐", "◓", "◑", "◒"}) || string(look.Glyphs.Ramp) != "abcdefgh" {
		t.Errorf("spinner %q and ramp %q", look.Glyphs.Spinner, string(look.Glyphs.Ramp))
	}
	if look.Brand.Welcome != "Cold water, clear head." || look.Brand.Goodbye != "Stay cold." {
		t.Errorf("brand %+v", look.Brand)
	}
	if look.Brand.Logo != "[accent]ICE[/] [#ff0000]|[/] BATH" || look.Brand.Hero != "[on surface]ICE[/]" {
		t.Errorf("banner logo %q and hero %q", look.Brand.Logo, look.Brand.Hero)
	}
	for _, bad := range []string{"glyphs: {prompt: 5}", "glyphs: {ramp: abc}", "glyphs: {spinner: [a, 2]}", "glyphs: {chords: x}"} {
		if _, err := Parse("bad", []byte(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
	if accent, ok := look.Part("accent"); !ok || accent != look.Accent {
		t.Errorf("the part accent is %v, want %v", accent, look.Accent)
	}
	if _, ok := look.Part("nothing"); ok {
		t.Error("a part of no name has a color")
	}
}

func TestIcebathGlyphsBellAndChordsAreSingleCell(t *testing.T) {
	g := IcebathGlyphs()
	for name, mark := range map[string]string{
		"Bell":   g.Bell,
		"Muted":  g.Muted,
		"pgup":   g.Chords["pgup"],
		"pgdown": g.Chords["pgdown"],
		"home":   g.Chords["home"],
		"end":    g.Chords["end"],
		"up":     g.Chords["up"],
		"down":   g.Chords["down"],
	} {
		if utf8.RuneCountInString(mark) != 1 || ansi.StringWidth(mark) != 1 {
			t.Errorf("%s glyph %q must be a single 1-cell code point (runes=%d width=%d)", name, mark, utf8.RuneCountInString(mark), ansi.StringWidth(mark))
		}
		if mark == "⍾" || mark == "⇞" || mark == "⇟" {
			t.Errorf("%s glyph %q uses an unsupported tofu-prone symbol", name, mark)
		}
	}
}
