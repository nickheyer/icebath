package stylefile

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// RGB is a color that a style file sets with #rrggbb
type RGB struct {
	R, G, B uint8
}

// Color reads a color written as #rrggbb. The # may be left out, and spaces around the color are ignored. False for any other text.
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

// Shape is the kind of value a glyph takes in a style file
type Shape int

const (
	// Text is one text that is not blank, such as the prompt glyph
	Text Shape = iota + 1
	// Symbol is one character that is not blank. A terminal may draw a combining mark beside the letter before it, so a glyph that sits
	// in a single cell takes one character and no more
	Symbol
	// Frames is a list of texts that are not blank, the frames the spinner turns through
	Frames
	// Ramp is one text with Steps symbols, from the lowest level in a bar graph to the highest
	Ramp
	// Fixed is a glyph that looks the same in every style, so a style file can't set it
	Fixed
)

// Steps is how many symbols a ramp has
const Steps = 8

// The built-in styles by name, sorted. A style file may start from one of them as its base, and may not take one of their names
var builtin = []string{"blackwall", "contrast", "cyberpunk", "dracula", "light", "plain", "taro"}

// DefaultName is the built-in style a session starts in, and the base for a style file that leaves base out. A light terminal starts in
// the light style instead
const DefaultName = "blackwall"

// Builtin lists the built-in styles by name, sorted
func Builtin() []string {
	return slices.Clone(builtin)
}

// Keys under colors, one for each part a style file paints
var parts = []string{"bg", "surface", "text", "text_dim", "steel", "steel_bright", "ghost", "accent", "ice", "pulse", "alive", "alarm"}

// Parts lists the keys under colors in a style file, such as accent and text_dim. Each key sets the color for one part in the style
func Parts() []string {
	return slices.Clone(parts)
}

// Every glyph a style file knows by name, with the shape its value takes
var shapes = func() map[string]Shape {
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
}()

// Glyphs lists every glyph a style file knows by name, with the shape its value takes. A Fixed glyph is known but can't be set
func Glyphs() map[string]Shape {
	return maps.Clone(shapes)
}

// Glyph names by the form they fold to
var folded = func() map[string]string {
	out := make(map[string]string, len(shapes))
	for name := range shapes {
		out[Fold(name)] = name
	}
	return out
}()

// Fold gives the form a glyph name is matched in: lower case, with underscores and outer spaces left out. Heavy_Tick, HEAVYTICK and
// heavy_tick all fold to heavytick
func Fold(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "")
}
