package stylefile

import (
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Verify that custom glyphs, brand strings, and banner art parse with case-insensitive glyph names.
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

// Verify that invalid style files are rejected with clear errors and line numbers.
func TestAStyleFileThatBreaksTheFormatIsRefused(t *testing.T) {
	for _, bad := range []struct {
		data string
		says string
		line int
	}{
		{"glyphs: {prompt: 5}", "Glyph prompt in the style frost must be a non-blank string, not 5.", 1},
		{"glyphs: {prompt: \"  \"}", "must be a non-blank string", 1},
		{"glyphs: {ramp: abc}", `Glyph ramp in the style frost must be a string of 8 symbols, not "abc".`, 1},
		{"glyphs: {spinner: [a, 2]}", "has frame 2, which must be a non-blank string", 1},
		{"glyphs: {spinner: x}", "must be a list of frames", 1},
		{"glyphs: {spinner: []}", "must include at least one frame", 1},
		{"glyphs: {chords: x}", "The style frost sets glyph chords, which is fixed across all styles.", 1},
		{"glyphs: {Ellipsis: x}", "sets glyph Ellipsis, which is fixed across all styles", 1},
		{"glyphs: {bell: ab}", "must be a single non-blank character", 1},
		{"glyphs:\n  prompt: x\n  Prompt: y\n", "defines glyph prompt twice (as prompt and Prompt).", 3},
		{"glyphs:\n  tool_prefix_is_no_mark_but: x\n", "defines unknown glyph tool_prefix_is_no_mark_but.", 2},
		{"glyphs: [prompt]", "Key glyphs in the style frost must be a mapping, not a list.", 1},
		{"name: [a]", "Key name in the style frost must be a string, not a list.", 1},
		{"name: Light", "The style light conflicts with a built-in style name.", 1},
		{"base: nord", "specifies unknown base style nord. Use blackwall, contrast, cyberpunk, dracula, light, plain " +
			"or taro.", 1},
		{"colors: 5", "Key colors in the style frost must be a mapping, not 5.", 1},
		{"colors:\n  bg: red\n", `The style frost sets color bg to "red", which is not a valid #rrggbb color.`, 2},
		{"colors:\n  bg: #ffffff\n", `because YAML parses #ffffff as a comment. Quote the color: "#ffffff".`, 2},
		{"colors:\n  ring: [\"#ffffff\", nope]\n", `The style frost has ring color "nope", which is not a valid #rrggbb color.`, 2},
		{"colors:\n  ring: [\"#ffffff\", [a]]\n", "has a list in its ring colors", 2},
		{"colors:\n  ring: \"#ffffff\"\n", `Key colors.ring in the style frost must be a list of colors, not "#ffffff".`, 2},
		{"brand:\n  welcome: {a: b}\n", "Key brand.welcome in the style frost must be a string, not a mapping.", 2},
		{"name: a\nname: b\n", "The style frost sets the key name twice, at lines 1 and 2.", 2},
		{"- a\n- b\n", "The style frost must be a YAML mapping, with keys such as name, base and colors.", 1},
		{"name: [a\n", "The style frost is not valid YAML: ", -1},
	} {
		_, err := Parse("frost", []byte(bad.data))
		refusal, ok := errors.AsType[*Error](err)
		switch {
		case !ok:
			t.Errorf("Parse(%q) err = %v, want *Error", bad.data, err)
		case !strings.Contains(refusal.Text, bad.says) || !strings.HasSuffix(refusal.Text, "."):
			t.Errorf("Parse(%q) err = %q, want substring %q", bad.data, refusal.Text, bad.says)
		case bad.line >= 0 && refusal.Line != bad.line:
			t.Errorf("Parse(%q) line = %d, want %d", bad.data, refusal.Line, bad.line)
		}
	}
	if _, err := Parse("", []byte("about: Cold")); err == nil || err.Error() != "The style is missing a name. Set one under the name key." {
		t.Errorf("Parse with empty name gave err = %v", err)
	}
}

// Verify #rrggbb color parsing (with or without #), YAML merges, empty overrides, and unrecognized key tracking.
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

// Verify that empty or null YAML documents use the fallback name and DefaultName.
func TestAnEmptyStyleFileTakesTheFallbackName(t *testing.T) {
	for _, data := range []string{"", "~", "\n\n"} {
		file, err := Parse(" Frost", []byte(data))
		if err != nil || file.Name != "frost" || file.Base != DefaultName || file.Colors != nil || file.Glyphs != nil ||
			file.Unread != nil {
			t.Errorf("%q gave %+v and %v", data, file, err)
		}
	}
}

// Verify #rrggbb parsing, lowercase Hex formatting, and rejection of invalid colors.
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
	for color, want := range map[RGB]string{
		{0x00, 0x00, 0x00}: "#000000",
		{0x05, 0x07, 0x0a}: "#05070a",
		{0xa0, 0xb0, 0xc0}: "#a0b0c0",
		{0xff, 0xff, 0xff}: "#ffffff",
	} {
		got := color.Hex()
		if got != want {
			t.Errorf("%v.Hex() = %q, want %q", color, got, want)
		}
		if parsed, ok := Color(got); !ok || parsed != color {
			t.Errorf("Color(%q) = (%v, %v), want (%v, true)", got, parsed, ok, color)
		}
	}
}

// Verify that glyph names fold uniquely and built-in style names are sorted and include DefaultName.
func TestTheFormatListsAgree(t *testing.T) {
	names := folded()
	if len(names) != len(shapes()) {
		t.Errorf("%d glyph names fold to %d forms", len(shapes()), len(names))
	}
	for name, shape := range Glyphs() {
		if shape < Text || shape > Fixed {
			t.Errorf("glyph %s has invalid shape %d", name, shape)
		}
		if names[Fold(name)] != name {
			t.Errorf("glyph %s folds to %s, mapped to %s", name, Fold(name), names[Fold(name)])
		}
	}
	if !slices.IsSorted(Builtin()) || !slices.Contains(Builtin(), DefaultName) {
		t.Errorf("Builtin() = %v must be sorted and contain %s", Builtin(), DefaultName)
	}
	if Fold(" Heavy_Tick ") != "heavytick" {
		t.Errorf("Heavy_Tick folds to %s", Fold(" Heavy_Tick "))
	}
}

// Verify built-in style catalog ordering, palette completeness, lookup normalization, and deep-clone isolation.
func TestBuiltinsAndBuiltinSpec(t *testing.T) {
	specs := Builtins()
	names := make([]string, len(specs))
	for i, spec := range specs {
		names[i] = spec.Name
	}
	wantNames := []string{"blackwall", "contrast", "cyberpunk", "dracula", "light", "plain", "taro"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("Builtins() names = %v, want %v", names, wantNames)
	}
	if !slices.Equal(Builtin(), names) {
		t.Fatalf("Builtin() = %v, want %v", Builtin(), names)
	}
	allParts := Parts()
	for _, spec := range specs {
		if spec.About == "" {
			t.Errorf("built-in style %q has empty About", spec.Name)
		}
		looked, ok := BuiltinSpec(spec.Name)
		if !ok {
			t.Fatalf("BuiltinSpec(%q) returned false", spec.Name)
		}
		if looked.Name != spec.Name || looked.About != spec.About || looked.Plain != spec.Plain ||
			!maps.Equal(looked.Colors, spec.Colors) || !slices.Equal(looked.Ring, spec.Ring) {
			t.Errorf("BuiltinSpec(%q) = %+v, want %+v", spec.Name, looked, spec)
		}
		if spec.Name == "plain" {
			if !spec.Plain || spec.Colors != nil || spec.Ring != nil {
				t.Errorf("plain spec = %+v, want Plain=true, Colors=nil, Ring=nil", spec)
			}
			continue
		}
		if spec.Plain {
			t.Errorf("built-in style %q unexpectedly sets Plain=true", spec.Name)
		}
		if len(spec.Colors) != len(allParts) {
			t.Errorf("built-in style %q has %d colors, want %d", spec.Name, len(spec.Colors), len(allParts))
		}
		for _, part := range allParts {
			if _, present := spec.Colors[part]; !present {
				t.Errorf("built-in style %q is missing color part %q", spec.Name, part)
			}
		}
		if len(spec.Ring) == 0 {
			t.Errorf("built-in style %q has empty Ring", spec.Name)
		}
	}
	if spec, ok := BuiltinSpec(" Taro "); !ok || spec.Name != "taro" || spec.Colors["accent"].Hex() != "#ffc857" {
		t.Errorf("BuiltinSpec(\" Taro \") = (%+v, %v), want taro with accent #ffc857", spec, ok)
	}
	for _, unknown := range []string{"", "unknown", "nord"} {
		if spec, ok := BuiltinSpec(unknown); ok || spec.Name != "" {
			t.Errorf("BuiltinSpec(%q) = (%+v, %v), want empty false", unknown, spec, ok)
		}
	}
	// Mutating returned specs must not mutate the built-in catalog.
	bw, _ := BuiltinSpec("blackwall")
	bw.Colors["accent"] = RGB{0x01, 0x02, 0x03}
	bw.Ring[0] = RGB{0x04, 0x05, 0x06}
	specs[0].Colors["bg"] = RGB{0x07, 0x08, 0x09}
	specs[0].Ring[0] = RGB{0x0a, 0x0b, 0x0c}
	fresh, _ := BuiltinSpec("blackwall")
	if fresh.Colors["bg"].Hex() != "#05070a" || fresh.Colors["accent"].Hex() != "#e3122b" || fresh.Ring[0].Hex() != "#3b5169" {
		t.Errorf("built-in blackwall was mutated to bg=%s accent=%s ring=%s", fresh.Colors["bg"].Hex(), fresh.Colors["accent"].Hex(), fresh.Ring[0].Hex())
	}
}

// Verify that File.Resolve overlays base colors, preserves Plain, overrides Ring when non-empty, and isolates mutations.
func TestFileResolve(t *testing.T) {
	bw, _ := BuiltinSpec(DefaultName)
	taro, _ := BuiltinSpec("taro")

	def := (File{}).Resolve()
	if def.Plain || !maps.Equal(def.Colors, bw.Colors) || !slices.Equal(def.Ring, bw.Ring) {
		t.Errorf("(File{}).Resolve() = %+v, want default blackwall", def)
	}

	overlaid, err := Parse("frost", []byte("base: taro\ncolors:\n  accent: \"#112233\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := overlaid.Resolve()
	wantColors := maps.Clone(taro.Colors)
	wantColors["accent"] = RGB{0x11, 0x22, 0x33}
	if got.Plain || !maps.Equal(got.Colors, wantColors) || !slices.Equal(got.Ring, taro.Ring) {
		t.Errorf("overlaid.Resolve() = %+v, want taro with accent #112233", got)
	}

	ringed, err := Parse("ringed", []byte("base: taro\ncolors:\n  ring: [\"#010203\", \"#040506\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	gotRing := ringed.Resolve()
	wantRing := []RGB{{0x01, 0x02, 0x03}, {0x04, 0x05, 0x06}}
	if gotRing.Plain || !maps.Equal(gotRing.Colors, taro.Colors) || !slices.Equal(gotRing.Ring, wantRing) {
		t.Errorf("ringed.Resolve() = %+v, want ring %v", gotRing, wantRing)
	}

	plainFile, err := Parse("mono", []byte("base: plain\n"))
	if err != nil {
		t.Fatal(err)
	}
	gotPlain := plainFile.Resolve()
	if !gotPlain.Plain || gotPlain.Colors != nil || gotPlain.Ring != nil {
		t.Errorf("plainFile.Resolve() = %+v, want Plain=true, Colors=nil, Ring=nil", gotPlain)
	}

	plainOverride, err := Parse("mono2", []byte("base: plain\ncolors:\n  accent: \"#ff8800\"\n  ring: [\"#00ff00\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	gotPlainOverride := plainOverride.Resolve()
	if !gotPlainOverride.Plain || !maps.Equal(gotPlainOverride.Colors, map[string]RGB{"accent": {0xff, 0x88, 0x00}}) ||
		!slices.Equal(gotPlainOverride.Ring, []RGB{{0x00, 0xff, 0x00}}) {
		t.Errorf("plainOverride.Resolve() = %+v, want Plain=true with accent #ff8800 and ring #00ff00", gotPlainOverride)
	}

	// Unknown base names on manually constructed File values fall back to DefaultName.
	fallback := (File{Base: "nonexistent"}).Resolve()
	if fallback.Plain || !maps.Equal(fallback.Colors, bw.Colors) || !slices.Equal(fallback.Ring, bw.Ring) {
		t.Errorf("unknown base Resolve() = %+v, want default blackwall", fallback)
	}

	// Mutating resolved outputs must not mutate the source File or built-in catalog.
	gotRing.Colors["accent"] = RGB{0xaa, 0xbb, 0xcc}
	gotRing.Ring[0] = RGB{0xdd, 0xee, 0xff}
	if ringed.Ring[0] != (RGB{0x01, 0x02, 0x03}) {
		t.Errorf("mutating Resolved.Ring mutated File.Ring to %v", ringed.Ring)
	}
	freshTaro, _ := BuiltinSpec("taro")
	if freshTaro.Colors["accent"] != taro.Colors["accent"] {
		t.Errorf("mutating Resolved.Colors mutated built-in taro accent to %v", freshTaro.Colors["accent"])
	}
}

// Verify that a mapping reached through << merges along many paths is expanded once, so a small file whose merges fan out at every
// level parses at once instead of expanding every path to the innermost mapping, and still gives the merged colors and their order.
func TestMergesThatFanOutParseOnce(t *testing.T) {
	var data strings.Builder
	data.WriteString("level0: &level0 {accent: \"#102030\", surface: \"#405060\"}\n")
	const levels, fan = 14, 9
	for i := 1; i <= levels; i++ {
		refs := make([]string, fan)
		for j := range refs {
			refs[j] = "*level" + strconv.Itoa(i-1)
		}
		data.WriteString("level" + strconv.Itoa(i) + ": &level" + strconv.Itoa(i) + " {<<: [" + strings.Join(refs, ", ") + "]}\n")
	}
	data.WriteString("colors: {<<: *level" + strconv.Itoa(levels) + ", surface: \"#000001\"}\n")
	type parsed struct {
		file File
		err  error
	}
	done := make(chan parsed, 1)
	go func() {
		file, err := Parse("fanned", []byte(data.String()))
		done <- parsed{file, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		want := map[string]RGB{"accent": {0x10, 0x20, 0x30}, "surface": {0x00, 0x00, 0x01}}
		if !maps.Equal(got.file.Colors, want) {
			t.Errorf("colors %v, want %v", got.file.Colors, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("a %d-byte style file whose merges fan out %d ways over %d levels did not parse within 10s", data.Len(), fan, levels)
	}
}
