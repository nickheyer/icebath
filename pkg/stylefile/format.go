package stylefile

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// RGB represents a 24-bit color parsed from #rrggbb.
type RGB struct {
	R, G, B uint8
}

// Color parses a #rrggbb hex color (with or without a leading # and surrounding whitespace).
func Color(text string) (RGB, bool) {
	digits := strings.TrimPrefix(strings.TrimSpace(text), "#")
	if len(digits) != 6 {
		return RGB{}, false
	}
	n, err := strconv.ParseUint(digits, 16, 32)
	if err != nil {
		return RGB{}, false
	}
	return RGB{R: uint8(n >> 16), G: uint8(n >> 8), B: uint8(n)}, true
}

// Hex formats c as a lowercase #rrggbb color string.
func (c RGB) Hex() string {
	return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B)
}

// Shape identifies the value format expected for a glyph in a style file.
type Shape int

const (
	// Text is a non-blank string, such as the prompt glyph.
	Text Shape = iota + 1
	// Symbol is a single non-blank rune so it renders within one terminal cell.
	Symbol
	// Frames is a non-empty list of non-blank spinner frame strings.
	Frames
	// Ramp is a single string containing Steps runes for bar graphs.
	Ramp
	// Fixed marks a glyph that cannot be overridden by style files.
	Fixed
)

// Steps is the number of runes required for a Ramp glyph.
const Steps = 8

// builtin lists the built-in style names in sorted order, derived from builtinCatalog on first use.
var builtin = sync.OnceValue(func() []string {
	catalog := builtinCatalog()
	out := make([]string, len(catalog))
	for i, spec := range catalog {
		out[i] = spec.Name
	}
	return out
})

// DefaultName is the default built-in style and fallback base style (light terminals default to "light").
const DefaultName = "blackwall"

// Builtin returns a sorted list of built-in style names.
func Builtin() []string {
	return slices.Clone(builtin())
}

// parts lists the color keys supported under colors.
var parts = []string{"bg", "surface", "text", "text_dim", "steel", "steel_bright", "ghost", "accent", "ice", "pulse", "alive", "alarm"}

// Parts returns the list of color keys supported under colors in a style file.
func Parts() []string {
	return slices.Clone(parts)
}

// shapes maps every recognized glyph name to its expected Shape, built on first use.
var shapes = sync.OnceValue(func() map[string]Shape {
	out := map[string]Shape{"bell": Symbol, "muted": Symbol, "spinner": Frames, "ramp": Ramp, "ellipsis": Fixed, "chords": Fixed}
	for _, name := range []string{"brand", "session", "trace", "agent", "approval", "metrics", "findings", "jobs", "mission", "sessions",
		"settings", "config", "palette", "terminal", "card", "profiles", "models", "rules", "hooks", "mcp", "tools", "keys", "ext", "flow",
		"read", "write", "edit", "glob", "grep", "shell", "output", "kill", "fetch", "spawn", "record", "plan", "server", "tool", "steer",
		"thinking", "compact", "hook", "note", "error", "flag", "ask", "child", "attach", "cursor", "marked", "live", "hollow", "check",
		"skip", "todo", "done", "active", "bullet", "mask", "fork", "send", "voice", "speak", "sep", "close", "prompt", "notch", "grip",
		"back", "forward", "info", "success", "warn", "fail", "search", "none", "rule", "dashed", "bar", "fill", "slide", "thumb",
		"switch_on", "switch_off", "caret", "up", "down", "track", "heavy", "tick", "heavy_tick", "hit", "full", "empty"} {
		out[name] = Text
	}
	return out
})

// Glyphs returns a map of recognized glyph names to their Shape.
func Glyphs() map[string]Shape {
	return maps.Clone(shapes())
}

// folded maps normalized glyph names to their canonical names, built on first use.
var folded = sync.OnceValue(func() map[string]string {
	known := shapes()
	out := make(map[string]string, len(known))
	for name := range known {
		out[Fold(name)] = name
	}
	return out
})

// Fold normalizes a glyph name by trimming whitespace, lowercasing, and removing underscores.
func Fold(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "")
}
