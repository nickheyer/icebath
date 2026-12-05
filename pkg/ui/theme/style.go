package theme

import (
	"cmp"
	"fmt"
	"image/color"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// A style file: its name, what it looks like, the style of the kit it starts from, the colors it sets, each by the part of the theme it
// paints, the marks it sets by their names, the words it greets and parts with, and its banner art in text
type styleFile struct {
	Name  string `yaml:"name"`
	About string `yaml:"about"`
	Base  string `yaml:"base"`
	// Marks by their names lower cased, such as prompt, tool or spinner: a text, the frames of the spinner as a list, the eight steps of
	// the ramp as one text
	Glyphs map[string]any `yaml:"glyphs"`
	Brand  struct {
		Welcome string `yaml:"welcome"`
		Goodbye string `yaml:"goodbye"`
	} `yaml:"brand"`
	Banner struct {
		Logo string `yaml:"logo"`
		Hero string `yaml:"hero"`
	} `yaml:"banner"`
	Colors struct {
		Bg          string   `yaml:"bg"`
		Surface     string   `yaml:"surface"`
		Text        string   `yaml:"text"`
		TextDim     string   `yaml:"text_dim"`
		Steel       string   `yaml:"steel"`
		SteelBright string   `yaml:"steel_bright"`
		Ghost       string   `yaml:"ghost"`
		Accent      string   `yaml:"accent"`
		Ice         string   `yaml:"ice"`
		Pulse       string   `yaml:"pulse"`
		Alive       string   `yaml:"alive"`
		Alarm       string   `yaml:"alarm"`
		Ring        []string `yaml:"ring"`
	} `yaml:"colors"`
}

// Theme of a style file: the colors it sets over those of the style of the kit it names as its base, the default style when it names none.
// Its name is the file's own, otherwise the one given
func Parse(fallback string, data []byte) (Theme, error) {
	var file styleFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return Theme{}, fmt.Errorf("style %s contains invalid YAML: %w", fallback, err)
	}
	look, ok := Named(cmp.Or(file.Base, DefaultName))
	if !ok {
		return Theme{}, fmt.Errorf("style %s uses unknown base style %s", fallback, file.Base)
	}
	look.Name = strings.ToLower(cmp.Or(strings.TrimSpace(file.Name), fallback))
	if _, kit := Named(look.Name); kit {
		return Theme{}, fmt.Errorf("style %s uses a built-in style name", look.Name)
	}
	look.About = cmp.Or(strings.TrimSpace(file.About), "Custom style")
	c := file.Colors
	for _, part := range []struct {
		into  *color.Color
		key   string
		value string
	}{
		{&look.Bg, "bg", c.Bg}, {&look.Surface, "surface", c.Surface}, {&look.Text, "text", c.Text}, {&look.TextDim, "text_dim", c.TextDim},
		{&look.Steel, "steel", c.Steel}, {&look.SteelBright, "steel_bright", c.SteelBright}, {&look.Ghost, "ghost", c.Ghost},
		{&look.Accent, "accent", c.Accent}, {&look.Ice, "ice", c.Ice}, {&look.Pulse, "pulse", c.Pulse}, {&look.Alive, "alive", c.Alive},
		{&look.Alarm, "alarm", c.Alarm},
	} {
		if strings.TrimSpace(part.value) == "" {
			continue
		}
		value, err := rgb(part.value)
		if err != nil {
			return Theme{}, fmt.Errorf("style %s sets %s to %q, which is not a #rrggbb color", look.Name, part.key, part.value)
		}
		*part.into = value
	}
	if len(c.Ring) > 0 {
		look.Ring = nil
		for _, value := range c.Ring {
			ring, err := rgb(value)
			if err != nil {
				return Theme{}, fmt.Errorf("style %s has invalid ring color %q; use #rrggbb", look.Name, value)
			}
			look.Ring = append(look.Ring, ring)
		}
	}
	if err := marked(&look.Glyphs, file.Glyphs); err != nil {
		return Theme{}, fmt.Errorf("the style %s %w", look.Name, err)
	}
	look.Brand = Brand{Welcome: strings.TrimSpace(file.Brand.Welcome), Goodbye: strings.TrimSpace(file.Brand.Goodbye),
		Logo: strings.Trim(file.Banner.Logo, "\n"), Hero: strings.Trim(file.Banner.Hero, "\n")}
	return look, nil
}

// Sets the marks a style file names over those of its base, each by its name lower cased with any underscores left out: one text for a
// mark, a list of texts for the frames of the spinner, one text of eight symbols for the steps of the ramp. The ellipsis is always three
// periods, so a style file can't set it.
func marked(into *Glyphs, named map[string]any) error {
	marks := reflect.ValueOf(into).Elem()
	for _, name := range slices.Sorted(maps.Keys(named)) {
		value := named[name]
		key := strings.ReplaceAll(strings.ToLower(name), "_", "")
		field := marks.FieldByNameFunc(func(field string) bool { return strings.ToLower(field) == key })
		switch {
		case !field.IsValid():
			return fmt.Errorf("unknown glyph %s", name)
		case key == "ellipsis":
			return fmt.Errorf("glyph %s cannot be set in a style file", name)
		case field.Kind() == reflect.String:
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return fmt.Errorf("glyph %s must be text, got %v", name, value)
			}
			field.SetString(text)
		case field.Type() == reflect.TypeFor[[]rune]():
			text, ok := value.(string)
			if !ok || utf8.RuneCountInString(text) != len(into.Ramp) {
				return fmt.Errorf("ramp %v must contain %d symbols", value, len(into.Ramp))
			}
			field.Set(reflect.ValueOf([]rune(text)))
		case field.Type() == reflect.TypeFor[[]string]():
			list, ok := value.([]any)
			var frames []string
			for _, item := range list {
				if text, isText := item.(string); isText && strings.TrimSpace(text) != "" {
					frames = append(frames, text)
				}
			}
			if !ok || len(frames) == 0 || len(frames) != len(list) {
				return fmt.Errorf("glyph %s must be a list of strings, got %v", name, value)
			}
			field.Set(reflect.ValueOf(frames))
		default:
			return fmt.Errorf("glyph %s cannot be set in a style file", name)
		}
	}
	return nil
}

// Color of a part of the style by the name a style file sets it by, such as accent or text_dim. false for a name of no part
func (t Theme) Part(name string) (color.Color, bool) {
	parts := map[string]color.Color{"bg": t.Bg, "surface": t.Surface, "text": t.Text, "text_dim": t.TextDim, "steel": t.Steel,
		"steel_bright": t.SteelBright, "ghost": t.Ghost, "accent": t.Accent, "ice": t.Ice, "pulse": t.Pulse, "alive": t.Alive, "alarm": t.Alarm}
	c, ok := parts[strings.ToLower(strings.TrimSpace(name))]
	return c, ok && c != nil
}

// Color of #rrggbb, for the banner art of a style
func RGB(value string) (color.Color, bool) {
	c, err := rgb(value)
	return c, err == nil
}

// Color of #rrggbb
func rgb(value string) (color.Color, error) {
	digits := strings.TrimPrefix(strings.TrimSpace(value), "#")
	if len(digits) != 6 {
		return nil, fmt.Errorf("not #rrggbb")
	}
	n, err := strconv.ParseUint(digits, 16, 32)
	if err != nil {
		return nil, err
	}
	return Hex(uint32(n)), nil
}
