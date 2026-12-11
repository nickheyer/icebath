package cardsig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// maxDepth bounds nesting in a canonicalized document so a hostile card cannot exhaust the stack.
const maxDepth = 128

// Canonical returns the RFC 8785 (JCS) bytes of the JSON document raw without its top-level "signatures" member, which is the detached
// payload Agent Card signatures are computed over. Duplicate member names, invalid UTF-8, non-finite numbers and trailing data are
// refused because a signer could not have produced one canonical form for them.
func Canonical(raw []byte) ([]byte, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("the card is not valid UTF-8")
	}
	if loneSurrogate(raw) {
		return nil, errors.New("the card escapes a UTF-16 surrogate that is not part of a pair")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out bytes.Buffer
	if err := canonicalValue(decoder, &out, 0, "signatures"); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("the card has data after its JSON value")
	}
	return out.Bytes(), nil
}

// loneSurrogate reports whether a JSON text escapes a UTF-16 surrogate that is not half of a pair. A JSON decoder turns one into U+FFFD,
// so the card would canonicalize to text no signer produced, and RFC 8785 (through I-JSON) refuses it.
func loneSurrogate(raw []byte) bool {
	unit := func(at int) (uint64, bool) {
		if at+4 > len(raw) {
			return 0, false
		}
		value, err := strconv.ParseUint(string(raw[at:at+4]), 16, 16)
		return value, err == nil
	}
	inside := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			inside = !inside
		case '\\':
			if !inside {
				continue
			}
			i++
			if i >= len(raw) || raw[i] != 'u' {
				continue
			}
			first, ok := unit(i + 1)
			if !ok {
				continue
			}
			i += 4
			switch {
			case first >= 0xdc00 && first <= 0xdfff:
				return true
			case first >= 0xd800 && first <= 0xdbff:
				if i+2 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
					return true
				}
				second, ok := unit(i + 3)
				if !ok || second < 0xdc00 || second > 0xdfff {
					return true
				}
				i += 6
			}
		}
	}
	return false
}

// canonicalValue writes the next JSON value from decoder in canonical form. drop names a member left out of the top-level object.
func canonicalValue(decoder *json.Decoder, out *bytes.Buffer, depth int, drop string) error {
	if depth > maxDepth {
		return errors.New("the card is nested too deeply")
	}
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("the card is not valid JSON: %w", err)
	}
	switch value := token.(type) {
	case json.Delim:
		switch value {
		case '{':
			return canonicalObject(decoder, out, depth, drop)
		case '[':
			out.WriteByte('[')
			for i := 0; decoder.More(); i++ {
				if i > 0 {
					out.WriteByte(',')
				}
				if err := canonicalValue(decoder, out, depth+1, ""); err != nil {
					return err
				}
			}
			if _, err := decoder.Token(); err != nil {
				return fmt.Errorf("the card is not valid JSON: %w", err)
			}
			out.WriteByte(']')
			return nil
		}
		return fmt.Errorf("the card has an unexpected %q", value)
	case string:
		canonicalString(out, value)
	case json.Number:
		number, err := canonicalNumber(string(value))
		if err != nil {
			return err
		}
		out.WriteString(number)
	case bool:
		out.WriteString(strconv.FormatBool(value))
	case nil:
		out.WriteString("null")
	}
	return nil
}

// member is one object member: its name and its canonical value bytes.
type member struct {
	name  string
	units []uint16
	value []byte
}

// canonicalObject writes the members of an object sorted by the UTF-16 code units of their names, as RFC 8785 section 3.2.3 requires.
func canonicalObject(decoder *json.Decoder, out *bytes.Buffer, depth int, drop string) error {
	var members []member
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("the card is not valid JSON: %w", err)
		}
		name, _ := token.(string)
		if seen[name] {
			return fmt.Errorf("the card repeats the member %q", name)
		}
		seen[name] = true
		var value bytes.Buffer
		if err := canonicalValue(decoder, &value, depth+1, ""); err != nil {
			return err
		}
		if drop != "" && name == drop {
			continue
		}
		members = append(members, member{name: name, units: utf16.Encode([]rune(name)), value: value.Bytes()})
	}
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("the card is not valid JSON: %w", err)
	}
	slices.SortFunc(members, func(a, b member) int { return slices.Compare(a.units, b.units) })
	out.WriteByte('{')
	for i, each := range members {
		if i > 0 {
			out.WriteByte(',')
		}
		canonicalString(out, each.name)
		out.WriteByte(':')
		out.Write(each.value)
	}
	out.WriteByte('}')
	return nil
}

// canonicalString writes s as a JSON string with the escapes ECMAScript JSON.stringify uses: the two-character forms for backspace, tab,
// newline, form feed, carriage return, quote and backslash, lowercase \u00XX for other control characters, and every other character
// as literal UTF-8.
func canonicalString(out *bytes.Buffer, s string) {
	const hex = "0123456789abcdef"
	out.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\t':
			out.WriteString(`\t`)
		case '\n':
			out.WriteString(`\n`)
		case '\f':
			out.WriteString(`\f`)
		case '\r':
			out.WriteString(`\r`)
		default:
			if c < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte(hex[c>>4])
				out.WriteByte(hex[c&0xf])
				continue
			}
			out.WriteByte(c)
		}
	}
	out.WriteByte('"')
}

// canonicalNumber formats a JSON number the way ECMAScript Number::toString does for an IEEE 754 double, as RFC 8785 section 3.2.2.3
// requires.
func canonicalNumber(literal string) (string, error) {
	value, err := strconv.ParseFloat(literal, 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
		return "", fmt.Errorf("the card has the number %s, which is outside the range JSON signatures support", literal)
	}
	if value == 0 {
		return "0", nil
	}
	sign := ""
	if value < 0 {
		sign, value = "-", -value
	}
	// The shortest round-trip digits and the decimal exponent of the first digit.
	scientific := strconv.FormatFloat(value, 'e', -1, 64)
	mantissa, exponent, _ := strings.Cut(scientific, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	power, _ := strconv.Atoi(exponent)
	k, n := len(digits), power+1
	switch {
	case k <= n && n <= 21:
		return sign + digits + strings.Repeat("0", n-k), nil
	case 0 < n && n <= 21:
		return sign + digits[:n] + "." + digits[n:], nil
	case -6 < n && n <= 0:
		return sign + "0." + strings.Repeat("0", -n) + digits, nil
	}
	shown := n - 1
	exp := "e+" + strconv.Itoa(shown)
	if shown < 0 {
		exp = "e-" + strconv.Itoa(-shown)
	}
	if k == 1 {
		return sign + digits + exp, nil
	}
	return sign + digits[:1] + "." + digits[1:] + exp, nil
}
