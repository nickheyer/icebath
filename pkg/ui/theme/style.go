package theme

import (
	"cmp"
	"image/color"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// Where each color a style file sets goes in Theme, as a field index by part name
var painted = fields(reflect.TypeFor[Theme](), stylefile.Parts())

// Where each glyph a style file knows goes in Glyphs, as a field index by glyph name
var drawn = fields(reflect.TypeFor[Glyphs](), slices.Collect(maps.Keys(stylefile.Glyphs())))

// fields finds the field each name goes in, matched the way stylefile folds names, and gives the field index by name. A name with no
// field is left out
func fields(t reflect.Type, names []string) map[string]int {
	out := make(map[string]int, len(names))
	for _, name := range names {
		field, ok := t.FieldByNameFunc(func(field string) bool { return stylefile.Fold(field) == stylefile.Fold(name) })
		if ok && len(field.Index) == 1 {
			out[name] = field.Index[0]
		}
	}
	return out
}

// Parse turns a style file into the theme it draws. The theme starts from the built-in style the file gives as its base, or from the
// default style when the file leaves base out, and takes the colors, glyphs, greetings and banner art the file sets. The stylefile
// package reads and checks the file, and Parse returns its errors unchanged.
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
		if i, ok := painted[part]; ok {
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
		i, ok := drawn[name]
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

// Part gives the color the style paints a part with, by the key a style file sets it under, such as accent or text_dim. False for any
// other key, and for a part the style leaves without a color
func (t Theme) Part(name string) (color.Color, bool) {
	i, ok := painted[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return nil, false
	}
	c, _ := reflect.ValueOf(t).Field(i).Interface().(color.Color)
	return c, c != nil
}

// RGB reads a #rrggbb color for banner art in a style. False for any other text
func RGB(value string) (color.Color, bool) {
	c, ok := stylefile.Color(value)
	if !ok {
		return nil, false
	}
	return paint(c), true
}

// paint gives the opaque color for a color a style file sets
func paint(c stylefile.RGB) color.Color {
	return color.RGBA{R: c.R, G: c.G, B: c.B, A: 0xff}
}
