package theme

import (
	"cmp"
	"image/color"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// painted maps style-file color keys to Theme field indices, built on first use.
var painted = sync.OnceValue(func() map[string]int { return fields(reflect.TypeFor[Theme](), stylefile.Parts()) })

// drawn maps style-file glyph keys to Glyphs field indices, built on first use.
var drawn = sync.OnceValue(func() map[string]int {
	return fields(reflect.TypeFor[Glyphs](), slices.Collect(maps.Keys(stylefile.Glyphs())))
})

// fields maps each key name to the index of the t field whose folded name equals the folded key, skipping unknown keys and keys that
// fold to more than one field.
func fields(t reflect.Type, names []string) map[string]int {
	at := make(map[string]int, t.NumField())
	for i := range t.NumField() {
		folded := stylefile.Fold(t.Field(i).Name)
		if _, twice := at[folded]; twice {
			at[folded] = -1
			continue
		}
		at[folded] = i
	}
	out := make(map[string]int, len(names))
	for _, name := range names {
		if i, ok := at[stylefile.Fold(name)]; ok && i >= 0 {
			out[name] = i
		}
	}
	return out
}

// Parse builds a Theme from a style file, layering custom colors, glyphs, brand strings,
// and banner art over the specified base theme (or the default theme if omitted).
func Parse(fallback string, data []byte) (Theme, error) {
	file, err := stylefile.Parse(fallback, data)
	if err != nil {
		return Theme{}, err
	}
	look, _ := Named(file.Base)
	look.Name = file.Name
	look.About = cmp.Or(file.About, "Custom style")
	colors := reflect.ValueOf(&look).Elem()
	for part, c := range file.Colors {
		if i, ok := painted()[part]; ok {
			colors.Field(i).Set(reflect.ValueOf(paint(c)))
		}
	}
	if len(file.Ring) > 0 {
		look.Ring = make([]color.Color, 0, len(file.Ring))
		for _, c := range file.Ring {
			look.Ring = append(look.Ring, paint(c))
		}
	}
	glyphs := reflect.ValueOf(&look.Glyphs).Elem()
	for name, glyph := range file.Glyphs {
		i, ok := drawn()[name]
		if !ok {
			continue
		}
		switch glyph.Shape {
		case stylefile.Frames:
			glyphs.Field(i).Set(reflect.ValueOf(glyph.Frames))
		case stylefile.Ramp:
			glyphs.Field(i).Set(reflect.ValueOf(glyph.Symbols))
		default:
			glyphs.Field(i).SetString(glyph.Text)
		}
	}
	look.Brand = Brand{Welcome: file.Welcome, Goodbye: file.Goodbye, Logo: file.Logo, Hero: file.Hero}
	return look, nil
}

// Part returns the Theme color for a style-file color key (such as "accent" or "text_dim"), or false if unset.
func (t Theme) Part(name string) (color.Color, bool) {
	i, ok := painted()[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return nil, false
	}
	c, _ := reflect.ValueOf(t).Field(i).Interface().(color.Color)
	return c, c != nil
}

// RGB parses a #rrggbb hex color string for banner art.
func RGB(value string) (color.Color, bool) {
	c, ok := stylefile.Color(value)
	if !ok {
		return nil, false
	}
	return paint(c), true
}

// paint converts a stylefile.RGB value to an opaque color.Color.
func paint(c stylefile.RGB) color.Color {
	return color.RGBA{R: c.R, G: c.G, B: c.B, A: 0xff}
}
