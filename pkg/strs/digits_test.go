package strs

import (
	"slices"
	"testing"
	"unicode"
)

func TestFoldingListsEveryRuneWithACaseOrbit(t *testing.T) {
	listed := Folding()
	if !slices.IsSorted(listed) || len(slices.Compact(slices.Clone(listed))) != len(listed) {
		t.Fatalf("Folding() is not in order without repeats")
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		_, found := slices.BinarySearch(listed, r)
		if folds := unicode.SimpleFold(r) != r; folds != found {
			t.Errorf("U+%04X: SimpleFold maps it elsewhere = %v, Folding() lists it = %v", r, folds, found)
		}
	}
}

// cpythonDigits lists the inclusive [first, last] code point ranges where CPython 3.14's chr(cp).isdigit() returns true.
var cpythonDigits = [][2]rune{
	{0x0030, 0x0039}, {0x00b2, 0x00b3}, {0x00b9, 0x00b9}, {0x0660, 0x0669}, {0x06f0, 0x06f9}, {0x07c0, 0x07c9}, {0x0966, 0x096f},
	{0x09e6, 0x09ef}, {0x0a66, 0x0a6f}, {0x0ae6, 0x0aef}, {0x0b66, 0x0b6f}, {0x0be6, 0x0bef}, {0x0c66, 0x0c6f}, {0x0ce6, 0x0cef},
	{0x0d66, 0x0d6f}, {0x0de6, 0x0def}, {0x0e50, 0x0e59}, {0x0ed0, 0x0ed9}, {0x0f20, 0x0f29}, {0x1040, 0x1049}, {0x1090, 0x1099},
	{0x1369, 0x1371}, {0x17e0, 0x17e9}, {0x1810, 0x1819}, {0x1946, 0x194f}, {0x19d0, 0x19da}, {0x1a80, 0x1a89}, {0x1a90, 0x1a99},
	{0x1b50, 0x1b59}, {0x1bb0, 0x1bb9}, {0x1c40, 0x1c49}, {0x1c50, 0x1c59}, {0x2070, 0x2070}, {0x2074, 0x2079}, {0x2080, 0x2089},
	{0x2460, 0x2468}, {0x2474, 0x247c}, {0x2488, 0x2490}, {0x24ea, 0x24ea}, {0x24f5, 0x24fd}, {0x24ff, 0x24ff}, {0x2776, 0x277e},
	{0x2780, 0x2788}, {0x278a, 0x2792}, {0xa620, 0xa629}, {0xa8d0, 0xa8d9}, {0xa900, 0xa909}, {0xa9d0, 0xa9d9}, {0xa9f0, 0xa9f9},
	{0xaa50, 0xaa59}, {0xabf0, 0xabf9}, {0xff10, 0xff19}, {0x104a0, 0x104a9}, {0x10a40, 0x10a43}, {0x10d30, 0x10d39}, {0x10d40, 0x10d49},
	{0x10e60, 0x10e68}, {0x11052, 0x1105a}, {0x11066, 0x1106f}, {0x110f0, 0x110f9}, {0x11136, 0x1113f}, {0x111d0, 0x111d9},
	{0x112f0, 0x112f9}, {0x11450, 0x11459}, {0x114d0, 0x114d9}, {0x11650, 0x11659}, {0x116c0, 0x116c9}, {0x116d0, 0x116e3},
	{0x11730, 0x11739}, {0x118e0, 0x118e9}, {0x11950, 0x11959}, {0x11bf0, 0x11bf9}, {0x11c50, 0x11c59}, {0x11d50, 0x11d59},
	{0x11da0, 0x11da9}, {0x11f50, 0x11f59}, {0x16130, 0x16139}, {0x16a60, 0x16a69}, {0x16ac0, 0x16ac9}, {0x16b50, 0x16b59},
	{0x16d70, 0x16d79}, {0x1ccf0, 0x1ccf9}, {0x1d7ce, 0x1d7ff}, {0x1e140, 0x1e149}, {0x1e2f0, 0x1e2f9}, {0x1e4f0, 0x1e4f9},
	{0x1e5f1, 0x1e5fa}, {0x1e950, 0x1e959}, {0x1f100, 0x1f10a}, {0x1fbf0, 0x1fbf9},
}

func TestDigitTakesEveryRunCPythonTakes(t *testing.T) {
	for _, run := range cpythonDigits {
		for _, r := range []rune{run[0], run[1]} {
			if !Digit(r) {
				t.Errorf("Digit(U+%04X) = false, want true (Python str.isdigit accepts it)", r)
			}
		}
		for _, r := range []rune{run[0] - 1, run[1] + 1} {
			if Digit(r) {
				t.Errorf("Digit(U+%04X) = true, want false (Python str.isdigit rejects it)", r)
			}
		}
	}
}

func TestDigitReadsAsPython(t *testing.T) {
	for _, c := range []struct {
		r    rune
		want bool
		why  string
	}{
		{'7', true, "an ASCII digit"},
		{0x0663, true, "ARABIC-INDIC DIGIT THREE (non-ASCII decimal digit)"},
		{0x0967, true, "DEVANAGARI DIGIT ONE (non-ASCII decimal digit)"},
		{0x1d7ce, true, "MATHEMATICAL BOLD DIGIT ZERO (supplementary plane decimal digit)"},
		{0x00b2, true, "SUPERSCRIPT TWO, a digit form"},
		{0x2081, true, "SUBSCRIPT ONE, a digit form"},
		{0x2460, true, "CIRCLED DIGIT ONE, a digit form"},
		{0x1369, true, "ETHIOPIC DIGIT ONE (Unicode category No digit)"},
		{0x2160, false, "ROMAN NUMERAL ONE, a letter number"},
		{0x216b, false, "ROMAN NUMERAL TWELVE, a letter number"},
		{0x00bd, false, "VULGAR FRACTION ONE HALF (non-digit number)"},
		{0x2469, false, "CIRCLED NUMBER TEN (multi-digit number symbol)"},
		{0x4e09, false, "CJK ideograph three (numeric ideograph, not a digit)"},
		{0x11de0, false, "first decimal digit from Unicode 17.0 (absent in CPython 3.14)"},
		{0x11de9, false, "last decimal digit from Unicode 17.0 (absent in CPython 3.14)"},
		{'a', false, "a letter"},
		{'.', false, "a full stop"},
		{-1, false, "invalid rune (-1)"},
	} {
		if got := Digit(c.r); got != c.want {
			t.Errorf("Digit(U+%04X) = %v, want %v: %s", c.r, got, c.want, c.why)
		}
	}
}

func TestDigitsReadsAWholeText(t *testing.T) {
	for _, c := range []struct {
		text string
		want bool
	}{
		{"", false},
		{"0", true},
		{"0123456789", true},
		{string([]rune{0x0663, 0x0664}), true},
		{"10" + string(rune(0x00b2)), true},
		{string([]rune{0x2460, 0x2461}), true},
		{"12a", false},
		{"-12", false},
		{"1.5", false},
		{" 12", false},
		{string([]rune{0x2160, 0x2161}), false},
		{string(rune(0x11de0)), false},
		{"\xff", false},
		{string(rune(0x1d7ce)) + "0", true},
		{string([]rune{0x1f100, 0x2488, 'x'}), false},
	} {
		if got := Digits(c.text); got != c.want {
			t.Errorf("Digits(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}
