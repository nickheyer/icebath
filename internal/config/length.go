package config

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Bound returns a pointer to length for Min/Max bounds.
func Bound(length time.Duration) *time.Duration {
	return &length
}

// unit returns the duration unit used for stored values, defaulting to one second.
func (s Setting) unit() time.Duration {
	if s.Unit <= 0 {
		return time.Second
	}
	return s.Unit
}

// UnitName returns the display name of the setting's duration unit.
func (s Setting) UnitName() string {
	return unitWord(s.unit())
}

// unitWord returns a length unit's shown name.
func unitWord(unit time.Duration) string {
	switch unit {
	case time.Millisecond:
		return "ms"
	case time.Minute:
		return "min"
	case time.Hour:
		return "h"
	case 24 * time.Hour:
		return "days"
	}
	return "s"
}

// byteUnit returns the bytes of a typed size unit in lower case and reports whether unit is one.
// K, M, G and T count 1024s like KiB to TiB, and KB to TB count 1000s.
func byteUnit(unit string) (float64, bool) {
	switch unit {
	case "b", "byte", "bytes":
		return 1, true
	case "k", "kib":
		return 1 << 10, true
	case "kb":
		return 1e3, true
	case "m", "mib":
		return 1 << 20, true
	case "mb":
		return 1e6, true
	case "g", "gib":
		return 1 << 30, true
	case "gb":
		return 1e9, true
	case "t", "tib":
		return 1 << 40, true
	case "tb":
		return 1e12, true
	}
	return 0, false
}

// Input parsing errors for invalid values.
var (
	errNoLength = errors.New("Enter a duration in s, m, or h.")
	errNoShare  = errors.New("Enter a percentage.")
	errNoSize   = errors.New("Enter a size in bytes, KiB, MiB, or GiB.")
	errNoNumber = errors.New("Enter a number.")
)

// InputOf returns a number input's opening text and the unit tag beside it.
// unit is a length's unit, and 0 means a plain number. A share opens in percent and a size in its largest whole unit.
func InputOf(value any, counts string, unit time.Duration) (text, tag string) {
	n, ok := typedNumber(value)
	switch {
	case unit > 0:
		tag = unitWord(unit)
		if ok && unit != 24*time.Hour {
			return typedLength(time.Duration(n * float64(unit))), tag
		}
	case counts == Share:
		tag = "%"
		if ok {
			return plainNumber(math.Round(n*100*1e9) / 1e9), tag
		}
	case counts == Bytes:
		if ok {
			return sizeIn(n)
		}
		tag = "bytes"
	default:
		tag = counts
	}
	if ok {
		return plainNumber(n), tag
	}
	if value == nil {
		return "", tag
	}
	return fmt.Sprint(value), tag
}

// Typed returns the value to store for text typed into a number input, or a length input when unit is not 0.
// A share takes a percent, a size a unit such as MiB, and a bare number counts in the tag InputOf gave.
// Blank text and a reference come back unchanged. It returns an error only for text that is not a valid value.
func Typed(text, counts string, unit time.Duration, tag string) (any, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || Referencing(trimmed) {
		return text, nil
	}
	switch {
	case unit > 0:
		length, ok := Length(trimmed, unit)
		if !ok {
			return nil, errNoLength
		}
		if length%unit == 0 {
			return int(length / unit), nil
		}
		return float64(length) / float64(unit), nil
	case counts == Share:
		number, percent := strings.CutSuffix(trimmed, "%")
		n, ok := parsedNumber(strings.TrimSpace(number))
		if !ok {
			return nil, errNoShare
		}
		if percent || tag == "%" {
			n /= 100
		}
		return n, nil
	case counts == Bytes:
		number, word := splitWord(trimmed)
		n, ok := parsedNumber(number)
		if word == "" {
			word = tag
		}
		scale, known := byteUnit(strings.ToLower(word))
		switch {
		case !ok || word != "" && !known:
			return nil, errNoSize
		case word == "":
			scale = 1
		}
		return wholeNumber(math.Round(n * scale)), nil
	}
	n, ok := parsedNumber(trimmed)
	if !ok {
		return nil, errNoNumber
	}
	return wholeNumber(n), nil
}

// typedNumber returns the number in a stored value or its text.
func typedNumber(value any) (float64, bool) {
	if text, ok := value.(string); ok {
		return parsedNumber(strings.TrimSpace(text))
	}
	return numeric(value)
}

// parsedNumber returns the number the text spells, and false when it spells none.
func parsedNumber(text string) (float64, bool) {
	n, err := strconv.ParseFloat(text, 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

// wholeNumber returns a whole number as an int, and any other unchanged.
func wholeNumber(n float64) any {
	if n == math.Trunc(n) && math.Abs(n) < 1<<53 {
		return int(n)
	}
	return n
}

// plainNumber returns the number in typed form, with no exponent.
func plainNumber(n float64) string {
	return strconv.FormatFloat(n, 'f', -1, 64)
}

// splitWord splits typed text into its number and the word of letters after it.
func splitWord(text string) (number, word string) {
	end := len(text)
	for end > 0 && unicode.IsLetter(rune(text[end-1])) {
		end--
	}
	return strings.TrimSpace(text[:end]), text[end:]
}

// sizeIn returns a byte count in the largest whole unit among GiB, MiB and KiB, or in bytes, with the unit.
func sizeIn(n float64) (string, string) {
	for _, unit := range []struct {
		word string
		size float64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
		if n != 0 && math.Mod(n, unit.size) == 0 {
			return plainNumber(n / unit.size), unit.word
		}
	}
	return plainNumber(n), "bytes"
}

// typedLength returns a length in typed form: 1h, 90s, 1.5s.
func typedLength(length time.Duration) string {
	if length%time.Millisecond == 0 {
		return shortLength(length)
	}
	return length.String()
}

// DefaultValue returns the setting's default value, converting time.Duration defaults to stored unit counts.
func (s Setting) DefaultValue() any {
	if s.Nullable {
		return nil
	}
	length, ok := s.Default.(time.Duration)
	if !ok {
		return s.Default
	}
	return s.Kept(length)
}

// numeric converts a decoded YAML/JSON numeric value to float64.
func numeric(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint64:
		return float64(v), true
	case float64:
		return v, !math.IsNaN(v)
	}
	return 0, false
}

// Length parses a duration string or unit-scaled number, clamping values beyond time.Duration limits.
func Length(value any, unit time.Duration) (time.Duration, bool) {
	if d, ok := value.(time.Duration); ok {
		return d, true
	}
	if text, ok := value.(string); ok {
		text = strings.TrimSpace(text)
		if length, err := time.ParseDuration(text); err == nil {
			return length, true
		}
		n, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return 0, false
		}
		value = n
	}
	n, ok := numeric(value)
	if !ok {
		return 0, false
	}
	if scaled := n * float64(unit); math.Abs(scaled) < math.MaxInt64 {
		return time.Duration(scaled), true
	}
	if n < 0 {
		return math.MinInt64, true
	}
	return math.MaxInt64, true
}

// Kept converts a time.Duration to the setting's stored unit count (int when exact, float64 otherwise).
func (s Setting) Kept(length time.Duration) any {
	if length%s.unit() == 0 {
		return int(length / s.unit())
	}
	return float64(length) / float64(s.unit())
}

// checkLength validates a duration value against bounds and Empty/Negative rules, returning the stored unit count.
func (s Setting) checkLength(value any) (any, error) {
	if text, ok := value.(string); ok && strings.TrimSpace(text) == "" && s.Empty {
		return s.Zeroed(), nil
	}
	length, ok := Length(value, s.unit())
	if !ok {
		return nil, fmt.Errorf("%s: %s", s.Title, s.Takes())
	}
	n, number := numeric(value)
	if text, ok := value.(string); ok {
		parsed, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		n, number = parsed, err == nil
	}
	if number && math.Abs(n*float64(s.unit())) >= math.MaxInt64 {
		return nil, fmt.Errorf("%s: at most %dh", s.Title, int(time.Duration(math.MaxInt64)/time.Hour))
	}
	// Zero is accepted as the empty value for Empty settings regardless of bounds.
	if s.Empty && length == 0 {
		return s.Kept(0), nil
	}
	if s.Min != nil && length < *s.Min || s.Max != nil && length > *s.Max {
		return nil, fmt.Errorf("%s: %s", s.Title, s.Takes())
	}
	// Reject negative durations unless Negative() is true.
	if length < 0 && !s.Negative() {
		return nil, fmt.Errorf("%s: 0 or more", s.Title)
	}
	return s.Kept(length), nil
}
