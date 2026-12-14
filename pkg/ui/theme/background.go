package theme

import (
	"image/color"
	"strconv"
	"strings"
)

// lightLuma is the relative luminance threshold above which a background is considered light.
const lightLuma = 0.6

// ParseColor parses terminal color specs in rgb:, rgba:, rgbi:, or #hex formats (3, 6, 9, or 12 hex digits),
// returning false for invalid formats or out-of-range components.
func ParseColor(spec string) (color.Color, bool) {
	spec = strings.TrimSpace(spec)
	lower := strings.ToLower(spec)
	switch {
	case strings.HasPrefix(lower, "rgb:"):
		return parts(spec[4:], 3)
	case strings.HasPrefix(lower, "rgba:"):
		return parts(spec[5:], 4)
	case strings.HasPrefix(lower, "rgbi:"):
		fields := strings.Split(spec[5:], "/")
		if len(fields) != 3 {
			return nil, false
		}
		var out [3]uint16
		for i, field := range fields {
			v, err := strconv.ParseFloat(field, 64)
			if err != nil || !(v >= 0 && v <= 1) {
				return nil, false
			}
			out[i] = uint16(v*0xffff + 0.5)
		}
		return color.RGBA64{R: out[0], G: out[1], B: out[2], A: 0xffff}, true
	case strings.HasPrefix(spec, "#"):
		digits := spec[1:]
		if len(digits) == 0 || len(digits)%3 != 0 || len(digits) > 12 {
			return nil, false
		}
		n := len(digits) / 3
		return parts(digits[:n]+"/"+digits[n:2*n]+"/"+digits[2*n:], 3)
	}
	return nil, false
}

// parts parses count slash-separated hex components (including alpha when count is 4) and scales them to 16 bits.
func parts(spec string, count int) (color.Color, bool) {
	fields := strings.Split(spec, "/")
	if len(fields) != count {
		return nil, false
	}
	var out [4]uint16
	out[3] = 0xffff
	for i, field := range fields {
		if len(field) == 0 || len(field) > 4 {
			return nil, false
		}
		v, err := strconv.ParseUint(field, 16, 16)
		if err != nil {
			return nil, false
		}
		top := uint64(1)<<(4*len(field)) - 1
		out[i] = uint16(v * 0xffff / top)
	}
	return color.RGBA64{R: out[0], G: out[1], B: out[2], A: out[3]}, true
}

// Lit reports whether c has relative luminance >= lightLuma; returns ok=false when c is nil.
func Lit(c color.Color) (light, ok bool) {
	if c == nil {
		return false, false
	}
	r, g, b, _ := c.RGBA()
	luma := (0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)) / 0xffff
	return luma >= lightLuma, true
}

// Answered reports whether an OSC 10 or OSC 11 reply (full sequence or body) represents a light color.
func Answered(reply string) (light, ok bool) {
	c, ok := ColorAnswered(reply)
	if !ok {
		return false, false
	}
	return Lit(c)
}

// ColorAnswered parses the color from a full or body-only OSC 10 or OSC 11 reply.
func ColorAnswered(reply string) (color.Color, bool) {
	body := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(reply, "\a"), "\x1b\\"), "\u009c"), "\x9c")
	body = strings.TrimPrefix(body, "\x1b]")
	body = strings.TrimPrefix(strings.TrimPrefix(body, "\u009d"), "\x9d")
	if code, rest, found := strings.Cut(body, ";"); found && (code == "10" || code == "11") {
		body = rest
	}
	return ParseColor(body)
}

// FromColorFGBG reports whether the background index in a COLORFGBG string is light (7 or 15).
func FromColorFGBG(value string) (light, ok bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return false, false
	}
	fields := strings.Split(value, ";")
	bg, err := strconv.Atoi(fields[len(fields)-1])
	if err != nil || bg < 0 || bg > 15 {
		return false, false
	}
	return bg == 7 || bg == 15, true
}

// Black reports whether c is pure black (0, 0, 0), which transparent terminals may report regardless of backdrop.
func Black(c color.Color) bool {
	if c == nil {
		return false
	}
	r, g, b, _ := c.RGBA()
	return r == 0 && g == 0 && b == 0
}
