package strs

import "unicode"

// Space reports whether r is whitespace per Python's str.isspace (Unicode White_Space plus U+001C-U+001F).
func Space(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// SpaceClass is the regex character-class contents matching Space, equivalent to Python's \s inside [...].
const SpaceClass = `\t\n\v\f\r\x1c-\x20\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`
