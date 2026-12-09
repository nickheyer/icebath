package strs

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Every character CPython 3.14 calls a digit (its Unicode 16.0.0 tables), listed from chr(cp).isdigit() over every code point rather than
// built on unicode.IsDigit. Go's tables are of a later Unicode version and call U+11DE0 to U+11DE9 decimal digits, which CPython 3.14 does
// not know; the decimal digits of the two agree at every other code point. The ranges not of category Nd are the digit forms: superscripts,
// subscripts, circled, parenthesized and dingbat digits, digits with a full stop or a comma, and the Ethiopic, New Tai Lue, Kharoshthi, Rumi
// and Brahmi digits that Unicode files as other numbers
var digitTable = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x0030, Hi: 0x0039, Stride: 1}, {Lo: 0x00b2, Hi: 0x00b3, Stride: 1}, {Lo: 0x00b9, Hi: 0x00b9, Stride: 1},
		{Lo: 0x0660, Hi: 0x0669, Stride: 1}, {Lo: 0x06f0, Hi: 0x06f9, Stride: 1}, {Lo: 0x07c0, Hi: 0x07c9, Stride: 1},
		{Lo: 0x0966, Hi: 0x096f, Stride: 1}, {Lo: 0x09e6, Hi: 0x09ef, Stride: 1}, {Lo: 0x0a66, Hi: 0x0a6f, Stride: 1},
		{Lo: 0x0ae6, Hi: 0x0aef, Stride: 1}, {Lo: 0x0b66, Hi: 0x0b6f, Stride: 1}, {Lo: 0x0be6, Hi: 0x0bef, Stride: 1},
		{Lo: 0x0c66, Hi: 0x0c6f, Stride: 1}, {Lo: 0x0ce6, Hi: 0x0cef, Stride: 1}, {Lo: 0x0d66, Hi: 0x0d6f, Stride: 1},
		{Lo: 0x0de6, Hi: 0x0def, Stride: 1}, {Lo: 0x0e50, Hi: 0x0e59, Stride: 1}, {Lo: 0x0ed0, Hi: 0x0ed9, Stride: 1},
		{Lo: 0x0f20, Hi: 0x0f29, Stride: 1}, {Lo: 0x1040, Hi: 0x1049, Stride: 1}, {Lo: 0x1090, Hi: 0x1099, Stride: 1},
		{Lo: 0x1369, Hi: 0x1371, Stride: 1}, {Lo: 0x17e0, Hi: 0x17e9, Stride: 1}, {Lo: 0x1810, Hi: 0x1819, Stride: 1},
		{Lo: 0x1946, Hi: 0x194f, Stride: 1}, {Lo: 0x19d0, Hi: 0x19da, Stride: 1}, {Lo: 0x1a80, Hi: 0x1a89, Stride: 1},
		{Lo: 0x1a90, Hi: 0x1a99, Stride: 1}, {Lo: 0x1b50, Hi: 0x1b59, Stride: 1}, {Lo: 0x1bb0, Hi: 0x1bb9, Stride: 1},
		{Lo: 0x1c40, Hi: 0x1c49, Stride: 1}, {Lo: 0x1c50, Hi: 0x1c59, Stride: 1}, {Lo: 0x2070, Hi: 0x2070, Stride: 1},
		{Lo: 0x2074, Hi: 0x2079, Stride: 1}, {Lo: 0x2080, Hi: 0x2089, Stride: 1}, {Lo: 0x2460, Hi: 0x2468, Stride: 1},
		{Lo: 0x2474, Hi: 0x247c, Stride: 1}, {Lo: 0x2488, Hi: 0x2490, Stride: 1}, {Lo: 0x24ea, Hi: 0x24ea, Stride: 1},
		{Lo: 0x24f5, Hi: 0x24fd, Stride: 1}, {Lo: 0x24ff, Hi: 0x24ff, Stride: 1}, {Lo: 0x2776, Hi: 0x277e, Stride: 1},
		{Lo: 0x2780, Hi: 0x2788, Stride: 1}, {Lo: 0x278a, Hi: 0x2792, Stride: 1}, {Lo: 0xa620, Hi: 0xa629, Stride: 1},
		{Lo: 0xa8d0, Hi: 0xa8d9, Stride: 1}, {Lo: 0xa900, Hi: 0xa909, Stride: 1}, {Lo: 0xa9d0, Hi: 0xa9d9, Stride: 1},
		{Lo: 0xa9f0, Hi: 0xa9f9, Stride: 1}, {Lo: 0xaa50, Hi: 0xaa59, Stride: 1}, {Lo: 0xabf0, Hi: 0xabf9, Stride: 1},
		{Lo: 0xff10, Hi: 0xff19, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x104a0, Hi: 0x104a9, Stride: 1}, {Lo: 0x10a40, Hi: 0x10a43, Stride: 1}, {Lo: 0x10d30, Hi: 0x10d39, Stride: 1},
		{Lo: 0x10d40, Hi: 0x10d49, Stride: 1}, {Lo: 0x10e60, Hi: 0x10e68, Stride: 1}, {Lo: 0x11052, Hi: 0x1105a, Stride: 1},
		{Lo: 0x11066, Hi: 0x1106f, Stride: 1}, {Lo: 0x110f0, Hi: 0x110f9, Stride: 1}, {Lo: 0x11136, Hi: 0x1113f, Stride: 1},
		{Lo: 0x111d0, Hi: 0x111d9, Stride: 1}, {Lo: 0x112f0, Hi: 0x112f9, Stride: 1}, {Lo: 0x11450, Hi: 0x11459, Stride: 1},
		{Lo: 0x114d0, Hi: 0x114d9, Stride: 1}, {Lo: 0x11650, Hi: 0x11659, Stride: 1}, {Lo: 0x116c0, Hi: 0x116c9, Stride: 1},
		{Lo: 0x116d0, Hi: 0x116e3, Stride: 1}, {Lo: 0x11730, Hi: 0x11739, Stride: 1}, {Lo: 0x118e0, Hi: 0x118e9, Stride: 1},
		{Lo: 0x11950, Hi: 0x11959, Stride: 1}, {Lo: 0x11bf0, Hi: 0x11bf9, Stride: 1}, {Lo: 0x11c50, Hi: 0x11c59, Stride: 1},
		{Lo: 0x11d50, Hi: 0x11d59, Stride: 1}, {Lo: 0x11da0, Hi: 0x11da9, Stride: 1}, {Lo: 0x11f50, Hi: 0x11f59, Stride: 1},
		{Lo: 0x16130, Hi: 0x16139, Stride: 1}, {Lo: 0x16a60, Hi: 0x16a69, Stride: 1}, {Lo: 0x16ac0, Hi: 0x16ac9, Stride: 1},
		{Lo: 0x16b50, Hi: 0x16b59, Stride: 1}, {Lo: 0x16d70, Hi: 0x16d79, Stride: 1}, {Lo: 0x1ccf0, Hi: 0x1ccf9, Stride: 1},
		{Lo: 0x1d7ce, Hi: 0x1d7ff, Stride: 1}, {Lo: 0x1e140, Hi: 0x1e149, Stride: 1}, {Lo: 0x1e2f0, Hi: 0x1e2f9, Stride: 1},
		{Lo: 0x1e4f0, Hi: 0x1e4f9, Stride: 1}, {Lo: 0x1e5f1, Hi: 0x1e5fa, Stride: 1}, {Lo: 0x1e950, Hi: 0x1e959, Stride: 1},
		{Lo: 0x1f100, Hi: 0x1f10a, Stride: 1}, {Lo: 0x1fbf0, Hi: 0x1fbf9, Stride: 1},
	},
	LatinOffset: 3,
}

// Whether a character is a digit as Python's str.isdigit reads it: a decimal digit of any script, or a digit form such as a superscript, a
// subscript or a circled digit
func Digit(r rune) bool {
	if r < utf8.RuneSelf {
		return '0' <= r && r <= '9'
	}
	return unicode.Is(digitTable, r)
}

// Whether a text is one or more digits as Python's str.isdigit reads it
func Digits(text string) bool {
	return text != "" && !strings.ContainsFunc(text, func(r rune) bool { return !Digit(r) })
}
