package strs

import "unicode"

// Whether r is whitespace as Python's str.isspace reads it: Unicode's White_Space characters and the four separators U+001C to U+001F
func Space(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// The characters Space accepts, written as the inside of a regular expression class: Python's \s is `[` + SpaceClass + `]` and its \S is
// `[^` + SpaceClass + `]`
const SpaceClass = `\t\n\v\f\r\x1c-\x20\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`
