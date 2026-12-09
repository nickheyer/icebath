package stylefile

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// A style file sets glyphs by name over its base, matching each name however it is written, and brings its greetings and banner art
func TestAStyleFileBringsItsGlyphsWordsAndArt(t *testing.T) {
	file, err := Parse("frost", []byte(`
name: Frost
base: Taro
glyphs:
  prompt: "❯"
  Heavy_Tick: "╬"
  spinner: ["◐", "◓", "◑", "◒"]
  ramp: "abcdefgh"
  bell: "!"
brand:
  welcome: "  Cold water, clear head.  "
  goodbye: Stay cold.
banner:
  logo: |
    [accent]ICE[/] [#ff0000]|[/] BATH
  hero: |

    [on surface]ICE[/]

`))
	if err != nil {
		t.Fatal(err)
	}
	if file.Name != "frost" || file.Base != "taro" {
		t.Errorf("name %q and base %q, want frost and taro", file.Name, file.Base)
	}
	prompt, tick, bell := file.Glyphs["prompt"], file.Glyphs["heavy_tick"], file.Glyphs["bell"]
	if len(file.Glyphs) != 5 || prompt.Shape != Text || prompt.Text != "❯" || tick.Shape != Text || tick.Text != "╬" ||
		bell.Shape != Symbol || bell.Text != "!" {
		t.Errorf("glyphs %+v, want prompt ❯, heavy_tick ╬ and bell !", file.Glyphs)
	}
	spinner, ramp := file.Glyphs["spinner"], file.Glyphs["ramp"]
	if spinner.Shape != Frames || !slices.Equal(spinner.Frames, []string{"◐", "◓", "◑", "◒"}) || ramp.Shape != Ramp ||
		string(ramp.Symbols) != "abcdefgh" {
		t.Errorf("spinner %+v and ramp %q", spinner, string(ramp.Symbols))
	}
	if file.Welcome != "Cold water, clear head." || file.Goodbye != "Stay cold." {
		t.Errorf("welcome %q and goodbye %q", file.Welcome, file.Goodbye)
	}
	if file.Logo != "[accent]ICE[/] [#ff0000]|[/] BATH" || file.Hero != "[on surface]ICE[/]" {
		t.Errorf("banner logo %q and hero %q", file.Logo, file.Hero)
	}
	if len(file.Colors) != 0 || len(file.Ring) != 0 || len(file.Unread) != 0 || file.About != "" {
		t.Errorf("colors %v, ring %v, unread %v and about %q from a file that sets only glyphs and words", file.Colors, file.Ring, file.Unread,
			file.About)
	}
}

// A file that breaks the format is refused with a sentence saying what to fix, at the line it is about
func TestAStyleFileThatBreaksTheFormatIsRefused(t *testing.T) {
	for _, bad := range []struct {
		data string
		says string
		line int
	}{
		{"glyphs: {prompt: 5}", "The glyph prompt in the style frost must be text that is not blank, not 5.", 1},
		{"glyphs: {prompt: \"  \"}", "must be text that is not blank", 1},
		{"glyphs: {ramp: abc}", `The glyph ramp in the style frost must be text with 8 symbols, not "abc".`, 1},
		{"glyphs: {spinner: [a, 2]}", "has the frame 2, and every frame must be text", 1},
		{"glyphs: {spinner: x}", "must be a list of frames", 1},
		{"glyphs: {spinner: []}", "must have at least one frame", 1},
		{"glyphs: {chords: x}", "The style frost sets the glyph chords, which looks the same in every style.", 1},
		{"glyphs: {Ellipsis: x}", "sets the glyph Ellipsis, which looks the same in every style", 1},
		{"glyphs: {bell: ab}", "must be one character that is not blank", 1},
		{"glyphs:\n  prompt: x\n  Prompt: y\n", "sets the glyph prompt twice, written prompt and Prompt.", 3},
		{"glyphs:\n  tool_prefix_is_no_mark_but: x\n", "sets the glyph tool_prefix_is_no_mark_but, which icebath does not have.", 2},
		{"glyphs: [prompt]", "The key glyphs in the style frost must be a mapping, not a list.", 1},
		{"name: [a]", "The key name in the style frost must be text, not a list.", 1},
		{"name: Light", "The style light has the same name as a built-in style.", 1},
		{"base: nord", "starts from the base nord, which is not a built-in style. Use blackwall, contrast, cyberpunk, dracula, light, plain " +
			"or taro.", 1},
		{"colors: 5", "The key colors in the style frost must be a mapping, not 5.", 1},
		{"colors:\n  bg: red\n", `The style frost sets the color bg to "red", which is not a #rrggbb color.`, 2},
		{"colors:\n  bg: #ffffff\n", `because YAML reads #ffffff as a comment. Put the color in quotes: "#ffffff".`, 2},
		{"colors:\n  ring: [\"#ffffff\", nope]\n", `The style frost has the ring color "nope", which is not a #rrggbb color.`, 2},
		{"colors:\n  ring: [\"#ffffff\", [a]]\n", "has a list in its ring colors", 2},
		{"colors:\n  ring: \"#ffffff\"\n", `The key colors.ring in the style frost must be a list of colors, not "#ffffff".`, 2},
		{"brand:\n  welcome: {a: b}\n", "The key brand.welcome in the style frost must be text, not a mapping.", 2},
		{"name: a\nname: b\n", "The style frost sets the key name twice, at lines 1 and 2.", 2},
		{"- a\n- b\n", "The style frost must be a YAML mapping, with keys such as name, base and colors.", 1},
		{"name: [a\n", "The style frost is not valid YAML: ", -1},
	} {
		_, err := Parse("frost", []byte(bad.data))
		refusal, ok := errors.AsType[*Error](err)
		switch {
		case !ok:
			t.Errorf("%q gave %v, want a refusal", bad.data, err)
		case !strings.Contains(refusal.Text, bad.says) || !strings.HasSuffix(refusal.Text, "."):
			t.Errorf("%q was refused with %q, want a sentence with %q", bad.data, refusal.Text, bad.says)
		case bad.line >= 0 && refusal.Line != bad.line:
			t.Errorf("%q was refused at line %d, want line %d", bad.data, refusal.Line, bad.line)
		}
	}
	if _, err := Parse("", []byte("about: Cold")); err == nil || err.Error() != "The style has no name. Give it a name under the key name." {
		t.Errorf("a style with no name gave %v", err)
	}
}

// Colors are read as #rrggbb with or without the #, an empty color keeps the base, merged keys count, and a key the format does not have
// is left out with the keys it may have meant
func TestAStyleFileSetsColorsAndListsWhatItDoesNotRead(t *testing.T) {
	file, err := Parse("Frost ", []byte(`about: "  Cold  "
shared: &shared
  accent: "#FF0080"
  surface: "#000000"
colors:
  <<: *shared
  surface: "#0a0b0c"
  text_dim: 112233
  bg: ""
  acent: "#000000"
  ring: ["#010203", " a0b0c0 "]
colour: x
`))
	if err != nil {
		t.Fatal(err)
	}
	if file.Name != "frost" || file.About != "Cold" {
		t.Errorf("name %q and about %q, want frost and Cold", file.Name, file.About)
	}
	want := map[string]RGB{"accent": {0xff, 0x00, 0x80}, "surface": {0x0a, 0x0b, 0x0c}, "text_dim": {0x11, 0x22, 0x33}}
	if len(file.Colors) != len(want) {
		t.Errorf("colors %v, want %v", file.Colors, want)
	}
	for part, c := range want {
		if file.Colors[part] != c {
			t.Errorf("the color %s is %v, want %v", part, file.Colors[part], c)
		}
	}
	if !slices.Equal(file.Ring, []RGB{{0x01, 0x02, 0x03}, {0xa0, 0xb0, 0xc0}}) {
		t.Errorf("ring %v", file.Ring)
	}
	if len(file.Unread) != 3 {
		t.Fatalf("unread %+v, want shared, colour and colors.acent", file.Unread)
	}
	for i, key := range []Unread{{Key: "shared", Line: 2}, {Key: "colour", Line: 12}, {Key: "colors.acent", Line: 10}} {
		if got := file.Unread[i]; got.Key != key.Key || got.Line != key.Line {
			t.Errorf("unread key %d is %s at line %d, want %s at line %d", i, got.Key, got.Line, key.Key, key.Line)
		}
	}
	if !slices.Contains(file.Unread[1].Known, "colors") || !slices.Contains(file.Unread[2].Known, "colors.accent") {
		t.Errorf("the keys known beside colour and colors.acent are %v and %v", file.Unread[1].Known, file.Unread[2].Known)
	}
}

// A file with nothing in it is a style by the fallback name over the default style
func TestAnEmptyStyleFileTakesTheFallbackName(t *testing.T) {
	for _, data := range []string{"", "~", "\n\n"} {
		file, err := Parse(" Frost", []byte(data))
		if err != nil || file.Name != "frost" || file.Base != DefaultName || file.Colors != nil || file.Glyphs != nil ||
			file.Unread != nil {
			t.Errorf("%q gave %+v and %v", data, file, err)
		}
	}
}

// Colors read as #rrggbb, the # optional, and nothing else reads as a color
func TestColorReadsRRGGBB(t *testing.T) {
	for text, want := range map[string]RGB{"#a0B0c0": {0xa0, 0xb0, 0xc0}, "010203": {0x01, 0x02, 0x03}, " #ffffff ": {0xff, 0xff, 0xff}} {
		if got, ok := Color(text); !ok || got != want {
			t.Errorf("%q read as %v, want %v", text, got, want)
		}
	}
	for _, text := range []string{"", "#", "#12345", "#1234567", "#12345g", "red", "0x1234"} {
		if got, ok := Color(text); ok {
			t.Errorf("%q read as the color %v", text, got)
		}
	}
}

// No two glyph names fold to the same form, and the built-in style names are sorted and include the default style
func TestTheFormatListsAgree(t *testing.T) {
	if len(folded) != len(shapes) {
		t.Errorf("%d glyph names fold to %d forms", len(shapes), len(folded))
	}
	for name, shape := range Glyphs() {
		if shape < Text || shape > Fixed {
			t.Errorf("the glyph %s takes the shape %d", name, shape)
		}
		if folded[Fold(name)] != name {
			t.Errorf("the glyph %s folds to %s, which stands for %s", name, Fold(name), folded[Fold(name)])
		}
	}
	if !slices.IsSorted(Builtin()) || !slices.Contains(Builtin(), DefaultName) {
		t.Errorf("the built-in styles %v are not sorted or leave out the default style %s", Builtin(), DefaultName)
	}
	if Fold(" Heavy_Tick ") != "heavytick" {
		t.Errorf("Heavy_Tick folds to %s", Fold(" Heavy_Tick "))
	}
}
