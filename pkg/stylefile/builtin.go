package stylefile

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Spec describes a built-in style with its metadata and optional 24-bit color palette.
type Spec struct {
	// Name is the canonical lowercase style name.
	Name string
	// About is the short style description.
	About string
	// Plain reports whether the style uses a 16-color palette without fixed 24-bit RGB colors.
	Plain bool
	// Colors maps color part names to 24-bit RGB values, or is nil when Plain is true.
	Colors map[string]RGB
	// Ring lists ordered ring accent colors, or is nil when Plain is true.
	Ring []RGB
}

// Builtins returns all built-in style specifications sorted by name.
func Builtins() []Spec {
	ordered := builtinCatalog()
	out := make([]Spec, len(ordered))
	for i, spec := range ordered {
		out[i] = cloneSpec(spec)
	}
	return out
}

// BuiltinSpec returns a deep copy of the built-in style specification for name, or false if unknown.
func BuiltinSpec(name string) (Spec, bool) {
	spec, ok := builtinIndex()[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return Spec{}, false
	}
	return cloneSpec(spec), true
}

// builtinCatalog returns the built-in style specifications sorted by name on first use.
var builtinCatalog = sync.OnceValue(func() []Spec {
	out := slices.Clone(builtinSpecs)
	slices.SortFunc(out, func(a, b Spec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
})

// builtinIndex maps each built-in style name to its canonical Spec on first use.
var builtinIndex = sync.OnceValue(func() map[string]Spec {
	catalog := builtinCatalog()
	out := make(map[string]Spec, len(catalog))
	for _, spec := range catalog {
		out[spec.Name] = spec
	}
	return out
})

// cloneSpec deep-copies spec so callers cannot mutate the built-in catalog.
func cloneSpec(spec Spec) Spec {
	spec.Colors = maps.Clone(spec.Colors)
	spec.Ring = slices.Clone(spec.Ring)
	return spec
}

// rgb converts a packed 24-bit 0xRRGGBB integer to an RGB value.
func rgb(v uint32) RGB {
	return RGB{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v)}
}

// builtinSpecs defines the canonical built-in styles.
var builtinSpecs = []Spec{
	{
		Name:  "blackwall",
		About: "Near black with a red accent",
		Colors: map[string]RGB{
			"bg":           rgb(0x05070a),
			"surface":      rgb(0x0a0e13),
			"text":         rgb(0xdfe9f2),
			"text_dim":     rgb(0x6c7f92),
			"steel":        rgb(0x18222d),
			"steel_bright": rgb(0x2a3a4b),
			"ghost":        rgb(0x131b25),
			"accent":       rgb(0xe3122b),
			"ice":          rgb(0x9cc7e8),
			"pulse":        rgb(0xe3122b),
			"alive":        rgb(0x7fc7a5),
			"alarm":        rgb(0xff4757),
		},
		Ring: []RGB{rgb(0x3b5169)},
	},
	{
		Name:  "contrast",
		About: "High contrast black and white with thick borders",
		Colors: map[string]RGB{
			"bg":           rgb(0x000000),
			"surface":      rgb(0x000000),
			"text":         rgb(0xffffff),
			"text_dim":     rgb(0xbfbfbf),
			"steel":        rgb(0xffffff),
			"steel_bright": rgb(0xffffff),
			"ghost":        rgb(0x808080),
			"accent":       rgb(0xffff00),
			"ice":          rgb(0x00ffff),
			"pulse":        rgb(0xff00ff),
			"alive":        rgb(0x00ff00),
			"alarm":        rgb(0xff0000),
		},
		Ring: []RGB{rgb(0x00ffff)},
	},
	{
		Name:  "cyberpunk",
		About: "Neon green on black",
		Colors: map[string]RGB{
			"bg":           rgb(0x000a00),
			"surface":      rgb(0x001200),
			"text":         rgb(0x00e038),
			"text_dim":     rgb(0x1a8a30),
			"steel":        rgb(0x003000),
			"steel_bright": rgb(0x004800),
			"ghost":        rgb(0x001a00),
			"accent":       rgb(0x00ff41),
			"ice":          rgb(0x00cc34),
			"pulse":        rgb(0xffb000),
			"alive":        rgb(0x00ff41),
			"alarm":        rgb(0xff003c),
		},
		Ring: []RGB{rgb(0x00ff41)},
	},
	{
		Name:  "dracula",
		About: "Purple and pink on slate",
		Colors: map[string]RGB{
			"bg":           rgb(0x282a36),
			"surface":      rgb(0x21222c),
			"text":         rgb(0xf8f8f2),
			"text_dim":     rgb(0x6272a4),
			"steel":        rgb(0x44475a),
			"steel_bright": rgb(0x6272a4),
			"ghost":        rgb(0x343746),
			"accent":       rgb(0xbd93f9),
			"ice":          rgb(0x8be9fd),
			"pulse":        rgb(0xff79c6),
			"alive":        rgb(0x50fa7b),
			"alarm":        rgb(0xff5555),
		},
		Ring: []RGB{rgb(0xbd93f9), rgb(0xff79c6), rgb(0x8be9fd), rgb(0xbd93f9)},
	},
	{
		Name:  "light",
		About: "Light background",
		Colors: map[string]RGB{
			"bg":           rgb(0xeef1f5),
			"surface":      rgb(0xfafbfd),
			"text":         rgb(0x141c26),
			"text_dim":     rgb(0x647081),
			"steel":        rgb(0xd3dae3),
			"steel_bright": rgb(0xb3bfcc),
			"ghost":        rgb(0xe3e8ee),
			"accent":       rgb(0xc8102e),
			"ice":          rgb(0x2f6f9f),
			"pulse":        rgb(0xc8102e),
			"alive":        rgb(0x2e8b63),
			"alarm":        rgb(0xd12f3f),
		},
		Ring: []RGB{rgb(0x7d93a9)},
	},
	{
		Name:  "plain",
		About: "16 colors and ASCII borders, for any terminal",
		Plain: true,
	},
	{
		Name:  "taro",
		About: "Deep indigo with amber, cyan and magenta",
		Colors: map[string]RGB{
			"bg":           rgb(0x070a12),
			"surface":      rgb(0x0c1120),
			"text":         rgb(0xd6def7),
			"text_dim":     rgb(0x667199),
			"steel":        rgb(0x2a3654),
			"steel_bright": rgb(0x4b5d8c),
			"ghost":        rgb(0x1c2544),
			"accent":       rgb(0xffc857),
			"ice":          rgb(0x5ff1ff),
			"pulse":        rgb(0xff4fd8),
			"alive":        rgb(0x7cff9e),
			"alarm":        rgb(0xff5f6d),
		},
		Ring: []RGB{rgb(0x5ff1ff), rgb(0x8a7dff), rgb(0xff4fd8), rgb(0x5ff1ff)},
	},
}
