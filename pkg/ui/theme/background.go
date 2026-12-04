package theme

import (
	"image/color"
	"strconv"
	"strings"
)

// Luma from which a background counts as light, alpha's: of the red, green and blue as they are sent, weighted as the eye takes them
const lightLuma = 0.6

// A color as an X server and the terminals write it in their answers: rgb: with 1 to 4 hex digits to each part, rgba: likewise with its
// alpha, rgbi: with each part a number from 0 to 1, and # with 3, 6, 9 or 12 hex digits, the same count for each part. false for anything
// else, a part of no hex digit, of more than four, or out of its range included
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

// The parts of a color written as hex digits split by slashes, each scaled from its count of digits to 16 bits, the last the alpha where
// there are four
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

// Whether a color of background is light, alpha's way: its luma at least 0.6; false for none
func Lit(c color.Color) (light, ok bool) {
	if c == nil {
		return false, false
	}
	r, g, b, _ := c.RGBA()
	luma := (0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)) / 0xffff
	return luma >= lightLuma, true
}

// Whether the color a terminal answered of its background or its foreground, OSC 11 or OSC 10, is light: the answer whole, as the
// terminal sent it with its end, BEL or ST, or its body alone. false for an answer that names no color
func Answered(reply string) (light, ok bool) {
	c, ok := ColorAnswered(reply)
	if !ok {
		return false, false
	}
	return Lit(c)
}

// The color a terminal answered of its background or its foreground, the answer whole or its body. false for one that names no color
func ColorAnswered(reply string) (color.Color, bool) {
	body := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(reply, "\a"), "\x1b\\"), "\x9c")
	body = strings.TrimPrefix(body, "\x1b]")
	body = strings.TrimPrefix(body, "\x9d")
	if code, rest, found := strings.Cut(body, ";"); found && (code == "10" || code == "11") {
		body = rest
	}
	return ParseColor(body)
}

// Whether the background a terminal's COLORFGBG names is light, alpha's reading: its last field the number of a color of the 16, 7 and 15
// light, any other dark. false for a value that names none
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

// Whether the color is black whole, as a terminal with a see-through profile answers whatever shows behind it
func Black(c color.Color) bool {
	if c == nil {
		return false
	}
	r, g, b, _ := c.RGBA()
	return r == 0 && g == 0 && b == 0
}
