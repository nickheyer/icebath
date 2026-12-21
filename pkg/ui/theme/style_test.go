package theme

import (
	"image/color"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// Verify that custom glyphs, brand strings, and banner art override the base theme, and invalid glyph definitions fail.
func TestAStyleFileBringsItsMarksWordsAndArt(t *testing.T) {
	file := `
name: Frost
base: taro
glyphs:
  prompt: "❯"
  tool_prefix_is_no_mark_but: x
`
	if _, err := Parse("frost", []byte(file)); err == nil || !strings.Contains(err.Error(), "tool_prefix_is_no_mark_but") {
		t.Fatalf("expected unknown glyph to fail, got err=%v", err)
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
		t.Errorf("glyphs prompt=%q heavy_tick=%q tool=%q; want ❯, ╬, %q", look.Glyphs.Prompt, look.Glyphs.HeavyTick,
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
			t.Errorf("expected %s to fail parsing", bad)
		}
	}
	if accent, ok := look.Part("accent"); !ok || accent != look.Accent {
		t.Errorf("Part(\"accent\") = %v, want %v", accent, look.Accent)
	}
	if _, ok := look.Part("nothing"); ok {
		t.Error("expected unknown part \"nothing\" to return false")
	}
}

// Verify that style files override specified colors, ring, name, and about while preserving remaining base colors.
func TestAStyleFilePaintsOverItsBase(t *testing.T) {
	look, err := Parse("frost", []byte("name: Frost\nabout: Cold\ncolors:\n  text_dim: \"#010203\"\n  ring: [\"#0a0b0c\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	base, _ := Named(stylefile.DefaultName)
	if look.Name != "frost" || look.About != "Cold" || look.TextDim != Hex(0x010203) || look.Accent != base.Accent {
		t.Errorf("got name=%q about=%q text_dim=%v accent=%v; want frost, Cold, #010203, %v", look.Name, look.About,
			look.TextDim, look.Accent, base.Accent)
	}
	if !slices.Equal(look.Ring, []color.Color{Hex(0x0a0b0c)}) {
		t.Errorf("ring %v", look.Ring)
	}
	if dim, ok := look.Part(" Text_Dim "); !ok || dim != Hex(0x010203) {
		t.Errorf("Part(\" Text_Dim \") = %v, want #010203", dim)
	}
	if plain, err := Parse("plainer", []byte("{}")); err != nil || plain.About != "Custom style" || plain.Name != "plainer" {
		t.Errorf("empty style file returned %+v, err=%v", plain.ID(), err)
	}
	if c, ok := RGB("#ff0080"); !ok || c != Hex(0xff0080) {
		t.Errorf("RGB(\"#ff0080\") = %v, want #ff0080", c)
	}
	if _, ok := RGB("accent"); ok {
		t.Error("expected RGB(\"accent\") to fail")
	}
}

// Verify exact parity between theme built-ins and stylefile.Builtins on names, metadata, colors, ring, and plain ANSI-16 fidelity.
func TestTheKitHasALookForEveryBuiltInStyle(t *testing.T) {
	if !slices.Equal(Names(), stylefile.Builtin()) {
		t.Fatalf("theme.Names() = %v, stylefile.Builtin() = %v", Names(), stylefile.Builtin())
	}
	specs := stylefile.Builtins()
	looks := All()
	if len(looks) != len(specs) {
		t.Fatalf("len(theme.All()) = %d, len(stylefile.Builtins()) = %d", len(looks), len(specs))
	}
	for i, spec := range specs {
		if looks[i].Name != spec.Name {
			t.Errorf("All()[%d].Name = %q, Builtins()[%d].Name = %q", i, looks[i].Name, i, spec.Name)
		}
		look, ok := Named(spec.Name)
		if !ok {
			t.Errorf("Named(%q) failed", spec.Name)
			continue
		}
		if look.Name != spec.Name || look.About != spec.About || look.Plain != spec.Plain {
			t.Errorf("Named(%q) metadata = (Name:%q About:%q Plain:%v), want (Name:%q About:%q Plain:%v)",
				spec.Name, look.Name, look.About, look.Plain, spec.Name, spec.About, spec.Plain)
		}
		if spec.Plain {
			if spec.Colors != nil || spec.Ring != nil {
				t.Errorf("plain spec has Colors=%v Ring=%v, want nil", spec.Colors, spec.Ring)
			}
			if look.Bg != lipgloss.Black || look.Surface != lipgloss.Black || look.Text != lipgloss.White ||
				look.TextDim != lipgloss.BrightBlack || look.Steel != lipgloss.BrightBlack || look.SteelBright != lipgloss.White ||
				look.Ghost != lipgloss.BrightBlack || look.Accent != lipgloss.Yellow || look.Ice != lipgloss.Cyan ||
				look.Pulse != lipgloss.Magenta || look.Alive != lipgloss.Green || look.Alarm != lipgloss.Red ||
				!slices.Equal(look.Ring, []color.Color{lipgloss.Cyan}) || look.Border != lipgloss.ASCIIBorder() ||
				!reflect.DeepEqual(look.Glyphs, ASCIIGlyphs()) {
				t.Errorf("Plain() did not retain ANSI-16 colors, ASCIIBorder, and ASCIIGlyphs")
			}
			continue
		}
		for _, part := range stylefile.Parts() {
			wantRGB, ok := spec.Colors[part]
			if !ok {
				t.Errorf("spec %q is missing color part %q", spec.Name, part)
				continue
			}
			gotColor, ok := look.Part(part)
			if !ok {
				t.Errorf("theme %q is missing color part %q", spec.Name, part)
				continue
			}
			wantColor := paint(wantRGB)
			if gotColor != wantColor || !SameColor(gotColor, wantColor) {
				t.Errorf("theme %q part %q = %v, want %v (%s)", spec.Name, part, gotColor, wantColor, wantRGB.Hex())
			}
		}
		if len(look.Ring) != len(spec.Ring) {
			t.Errorf("theme %q Ring len = %d, want %d", spec.Name, len(look.Ring), len(spec.Ring))
			continue
		}
		for j, wantRGB := range spec.Ring {
			wantColor := paint(wantRGB)
			if look.Ring[j] != wantColor || !SameColor(look.Ring[j], wantColor) {
				t.Errorf("theme %q Ring[%d] = %v, want %v (%s)", spec.Name, j, look.Ring[j], wantColor, wantRGB.Hex())
			}
		}
	}
}

// Verify that theme.Parse agrees with stylefile.File.Resolve on resolved colors, ring, and Plain flag.
func TestParseMatchesStylefileResolve(t *testing.T) {
	cases := []struct {
		name string
		data string
	}{
		{
			name: "frost",
			data: "base: taro\ncolors:\n  accent: \"#112233\"\n  ring: [\"#010203\", \"#040506\"]\n",
		},
		{
			name: "dusk",
			data: "colors:\n  text_dim: \"#334455\"\n",
		},
		{
			name: "mono",
			data: "base: plain\ncolors:\n  accent: \"#ff8800\"\n",
		},
	}
	for _, tc := range cases {
		file, err := stylefile.Parse(tc.name, []byte(tc.data))
		if err != nil {
			t.Fatalf("stylefile.Parse(%q): %v", tc.name, err)
		}
		resolved := file.Resolve()
		look, err := Parse(tc.name, []byte(tc.data))
		if err != nil {
			t.Fatalf("theme.Parse(%q): %v", tc.name, err)
		}
		if look.Plain != resolved.Plain {
			t.Errorf("%q Plain = %v, want %v", tc.name, look.Plain, resolved.Plain)
		}
		for part, wantRGB := range resolved.Colors {
			gotColor, ok := look.Part(part)
			if !ok || gotColor != paint(wantRGB) {
				t.Errorf("%q part %q = (%v, %v), want %v", tc.name, part, gotColor, ok, paint(wantRGB))
			}
		}
		if resolved.Plain && look.Bg != lipgloss.Black {
			t.Errorf("%q Bg = %v, want lipgloss.Black", tc.name, look.Bg)
		}
		if len(resolved.Ring) > 0 {
			if len(look.Ring) != len(resolved.Ring) {
				t.Errorf("%q Ring len = %d, want %d", tc.name, len(look.Ring), len(resolved.Ring))
				continue
			}
			for i, wantRGB := range resolved.Ring {
				if look.Ring[i] != paint(wantRGB) {
					t.Errorf("%q Ring[%d] = %v, want %v", tc.name, i, look.Ring[i], paint(wantRGB))
				}
			}
		}
	}
}

// Verify 1:1 field mapping between stylefile color/glyph definitions and Theme/Glyphs structs.
func TestEveryPartAndGlyphOfAStyleFileHasAField(t *testing.T) {
	themes := reflect.TypeFor[Theme]()
	painting := 0
	for i := range themes.NumField() {
		if themes.Field(i).Type == reflect.TypeFor[color.Color]() {
			painting++
		}
	}
	if len(painted()) != len(stylefile.Parts()) || painting != len(painted()) {
		t.Errorf("len(stylefile.Parts())=%d len(painted)=%d themeColorFields=%d", len(stylefile.Parts()), len(painted()), painting)
	}
	for _, part := range stylefile.Parts() {
		if i, ok := painted()[part]; !ok || themes.Field(i).Type != reflect.TypeFor[color.Color]() {
			t.Errorf("part %s is missing a Theme color field", part)
		}
	}
	fills := map[stylefile.Shape]reflect.Type{stylefile.Text: reflect.TypeFor[string](), stylefile.Symbol: reflect.TypeFor[string](),
		stylefile.Frames: reflect.TypeFor[[]string](), stylefile.Ramp: reflect.TypeFor[[]rune]()}
	glyphs := reflect.TypeFor[Glyphs]()
	taken := map[int]string{}
	for name, shape := range stylefile.Glyphs() {
		i, ok := drawn()[name]
		if !ok {
			t.Errorf("glyph %s is missing a Glyphs field", name)
			continue
		}
		if other, twice := taken[i]; twice {
			t.Errorf("glyphs %s and %s map to the same field %s", name, other, glyphs.Field(i).Name)
		}
		taken[i] = name
		if want, fixed := fills[shape]; fixed && glyphs.Field(i).Type != want {
			t.Errorf("glyph %s expects type %v, field has %v", name, want, glyphs.Field(i).Type)
		}
	}
	if len(taken) != glyphs.NumField() {
		t.Errorf("mapped %d glyphs, Glyphs has %d fields", len(taken), glyphs.NumField())
	}
	for _, look := range All() {
		if len(look.Glyphs.Ramp) != stylefile.Steps {
			t.Errorf("ramp in %s has %d symbols, want %d", look.Name, len(look.Glyphs.Ramp), stylefile.Steps)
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
