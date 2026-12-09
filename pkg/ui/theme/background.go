package theme

import (
	"image/color"
	"strconv"
	"strings"
)

// lightLuma is the luma from which a background counts as light, the same threshold that alpha uses. The luma weights the encoded red,
// green and blue values by how strongly the eye perceives each color.
const lightLuma = 0.6

// ParseColor parses a color in the forms that an X server and terminals use in their answers: rgb: with 1 to 4 hex digits for each part,
// rgba: the same with an alpha part, rgbi: with each part a number from 0 to 1, and # with 3, 6, 9 or 12 hex digits and the same count
// for each part. It returns false when the form is anything else, or when a part has no hex digits, more than four digits, or a value out
// of range.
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

// parts parses count hex parts split by slashes and scales each part from its digit count to 16 bits. When count is 4, the last part is
// the alpha.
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

// Lit reports whether a background color is light the way alpha judges it: its luma is at least lightLuma. ok is false when c is nil.
func Lit(c color.Color) (light, ok bool) {
	if c == nil {
		return false, false
	}
	r, g, b, _ := c.RGBA()
	luma := (0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)) / 0xffff
	return luma >= lightLuma, true
}

// Answered reports whether the background or foreground color in a terminal answer to OSC 11 or OSC 10 is light. reply is either the
// full answer, unchanged from the terminal with its BEL or ST ending, or only the answer body. ok is false when the answer has no color.
func Answered(reply string) (light, ok bool) {
	c, ok := ColorAnswered(reply)
	if !ok {
		return false, false
	}
	return Lit(c)
}

// ColorAnswered returns the background or foreground color from a terminal answer to OSC 11 or OSC 10, given the full answer or only its
// body. It returns false when the answer has no color.
func ColorAnswered(reply string) (color.Color, bool) {
	body := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(reply, "\a"), "\x1b\\"), "\x9c")
	body = strings.TrimPrefix(body, "\x1b]")
	body = strings.TrimPrefix(body, "\x9d")
	if code, rest, found := strings.Cut(body, ";"); found && (code == "10" || code == "11") {
		body = rest
	}
	return ParseColor(body)
}

// FromColorFGBG reports whether the background in a terminal COLORFGBG value is light, the same way alpha reads that value. The last field
// is a color number from 0 to 15, and 7 and 15 are light while every other number is dark. ok is false when the last field is not a color
// number from 0 to 15.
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

// Black reports whether the color is pure black, which a terminal with a see-through profile reports regardless of what shows behind it.
func Black(c color.Color) bool {
	if c == nil {
		return false
	}
	r, g, b, _ := c.RGBA()
	return r == 0 && g == 0 && b == 0
}
