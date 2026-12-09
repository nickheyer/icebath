package theme

import (
	"image/color"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// A style file sets glyphs by name over its base, says its greetings and brings its banner art. An unknown glyph, or a glyph set to the
// wrong kind of value, refuses the file
func TestAStyleFileBringsItsMarksWordsAndArt(t *testing.T) {
	file := `
name: Frost
base: taro
glyphs:
  prompt: "❯"
  tool_prefix_is_no_mark_but: x
`
	if _, err := Parse("frost", []byte(file)); err == nil || !strings.Contains(err.Error(), "tool_prefix_is_no_mark_but") {
		t.Fatalf("an unknown glyph was taken: %v", err)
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
		t.Error("a part named nothing has a color")
	}
}

// A style file paints its colors and ring over its base, keeps the base color for each part it leaves out, and takes the name and about it
// gives
func TestAStyleFilePaintsOverItsBase(t *testing.T) {
	look, err := Parse("frost", []byte("name: Frost\nabout: Cold\ncolors:\n  text_dim: \"#010203\"\n  ring: [\"#0a0b0c\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	base, _ := Named(stylefile.DefaultName)
	if look.Name != "frost" || look.About != "Cold" || look.TextDim != Hex(0x010203) || look.Accent != base.Accent {
		t.Errorf("name %q, about %q, text_dim %v and accent %v, want frost, Cold, #010203 and the base's %v", look.Name, look.About,
			look.TextDim, look.Accent, base.Accent)
	}
	if !slices.Equal(look.Ring, []color.Color{Hex(0x0a0b0c)}) {
		t.Errorf("ring %v", look.Ring)
	}
	if dim, ok := look.Part(" Text_Dim "); !ok || dim != Hex(0x010203) {
		t.Errorf("the part text_dim is %v", dim)
	}
	if plain, err := Parse("plainer", []byte("{}")); err != nil || plain.About != "Custom style" || plain.Name != "plainer" {
		t.Errorf("a file that sets nothing gave %+v and %v", plain.ID(), err)
	}
	if c, ok := RGB("#ff0080"); !ok || c != Hex(0xff0080) {
		t.Errorf("#ff0080 reads as %v", c)
	}
	if _, ok := RGB("accent"); ok {
		t.Error("accent reads as a #rrggbb color")
	}
}

// The kit has a look for every built-in style that stylefile lists, and every look in the kit is listed
func TestTheKitHasALookForEveryBuiltInStyle(t *testing.T) {
	if !slices.Equal(Names(), stylefile.Builtin()) {
		t.Errorf("the kit has the styles %v, and a style file may start from %v", Names(), stylefile.Builtin())
	}
	for _, name := range stylefile.Builtin() {
		if look, ok := Named(name); !ok || look.Name != name {
			t.Errorf("the built-in style %s has no look", name)
		}
	}
}

// Every color part and every glyph stylefile knows has a field in the kit, of the type its shape fills, and every field for a color part
// or a glyph is one stylefile knows
func TestEveryPartAndGlyphOfAStyleFileHasAField(t *testing.T) {
	themes := reflect.TypeFor[Theme]()
	painting := 0
	for i := range themes.NumField() {
		if themes.Field(i).Type == reflect.TypeFor[color.Color]() {
			painting++
		}
	}
	if len(painted) != len(stylefile.Parts()) || painting != len(painted) {
		t.Errorf("%d parts have %d fields, and the theme paints %d colors", len(stylefile.Parts()), len(painted), painting)
	}
	for _, part := range stylefile.Parts() {
		if i, ok := painted[part]; !ok || themes.Field(i).Type != reflect.TypeFor[color.Color]() {
			t.Errorf("the part %s has no color field", part)
		}
	}
	fills := map[stylefile.Shape]reflect.Type{stylefile.Text: reflect.TypeFor[string](), stylefile.Symbol: reflect.TypeFor[string](),
		stylefile.Frames: reflect.TypeFor[[]string](), stylefile.Ramp: reflect.TypeFor[[]rune]()}
	glyphs := reflect.TypeFor[Glyphs]()
	taken := map[int]string{}
	for name, shape := range stylefile.Glyphs() {
		i, ok := drawn[name]
		if !ok {
			t.Errorf("the glyph %s has no field", name)
			continue
		}
		if other, twice := taken[i]; twice {
			t.Errorf("the glyphs %s and %s share the field %s", name, other, glyphs.Field(i).Name)
		}
		taken[i] = name
		if want, fixed := fills[shape]; fixed && glyphs.Field(i).Type != want {
			t.Errorf("the glyph %s takes %v, and its field is %v", name, want, glyphs.Field(i).Type)
		}
	}
	if len(taken) != glyphs.NumField() {
		t.Errorf("stylefile knows %d glyphs, and Glyphs has %d fields", len(taken), glyphs.NumField())
	}
	for _, look := range All() {
		if len(look.Glyphs.Ramp) != stylefile.Steps {
			t.Errorf("the ramp in %s has %d symbols, want %d", look.Name, len(look.Glyphs.Ramp), stylefile.Steps)
		}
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
