package chat

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

// Python's case operations on strings follow CPython's Objects/unicodeobject.c (do_upper, do_lower, do_title, do_capitalize,
// do_swapcase, do_casefold and the is* methods) with the mappings that Tools/unicode/makeunicodedata.py builds. A character's mapping is
// its unconditional SpecialCasing.txt entry when that entry exists, otherwise its simple UnicodeData.txt mapping, and the titlecase falls
// back to the uppercase, like Go's tables. The conditional entries are left out except for the final sigma, which handle_capital_sigma
// decides. Case folding uses the C and F entries in CaseFolding.txt, and a character without an entry folds to itself.

// specialCasing maps every character that Unicode 17.0.0's SpecialCasing.txt maps unconditionally to its lowercase, titlecase and
// uppercase, read from that file.
var specialCasing = map[rune][3]string{
	0x00DF: {"\u00DF", "\u0053\u0073", "\u0053\u0053"},             // LATIN SMALL LETTER SHARP S
	0x0130: {"\u0069\u0307", "\u0130", "\u0130"},                   // LATIN CAPITAL LETTER I WITH DOT ABOVE
	0xFB00: {"\uFB00", "\u0046\u0066", "\u0046\u0046"},             // LATIN SMALL LIGATURE FF
	0xFB01: {"\uFB01", "\u0046\u0069", "\u0046\u0049"},             // LATIN SMALL LIGATURE FI
	0xFB02: {"\uFB02", "\u0046\u006C", "\u0046\u004C"},             // LATIN SMALL LIGATURE FL
	0xFB03: {"\uFB03", "\u0046\u0066\u0069", "\u0046\u0046\u0049"}, // LATIN SMALL LIGATURE FFI
	0xFB04: {"\uFB04", "\u0046\u0066\u006C", "\u0046\u0046\u004C"}, // LATIN SMALL LIGATURE FFL
	0xFB05: {"\uFB05", "\u0053\u0074", "\u0053\u0054"},             // LATIN SMALL LIGATURE LONG S T
	0xFB06: {"\uFB06", "\u0053\u0074", "\u0053\u0054"},             // LATIN SMALL LIGATURE ST
	0x0587: {"\u0587", "\u0535\u0582", "\u0535\u0552"},             // ARMENIAN SMALL LIGATURE ECH YIWN
	0xFB13: {"\uFB13", "\u0544\u0576", "\u0544\u0546"},             // ARMENIAN SMALL LIGATURE MEN NOW
	0xFB14: {"\uFB14", "\u0544\u0565", "\u0544\u0535"},             // ARMENIAN SMALL LIGATURE MEN ECH
	0xFB15: {"\uFB15", "\u0544\u056B", "\u0544\u053B"},             // ARMENIAN SMALL LIGATURE MEN INI
	0xFB16: {"\uFB16", "\u054E\u0576", "\u054E\u0546"},             // ARMENIAN SMALL LIGATURE VEW NOW
	0xFB17: {"\uFB17", "\u0544\u056D", "\u0544\u053D"},             // ARMENIAN SMALL LIGATURE MEN XEH
	0x0149: {"\u0149", "\u02BC\u004E", "\u02BC\u004E"},             // LATIN SMALL LETTER N PRECEDED BY APOSTROPHE
	0x0390: {"\u0390", "\u0399\u0308\u0301", "\u0399\u0308\u0301"}, // GREEK SMALL LETTER IOTA WITH DIALYTIKA AND TONOS
	0x03B0: {"\u03B0", "\u03A5\u0308\u0301", "\u03A5\u0308\u0301"}, // GREEK SMALL LETTER UPSILON WITH DIALYTIKA AND TONOS
	0x01F0: {"\u01F0", "\u004A\u030C", "\u004A\u030C"},             // LATIN SMALL LETTER J WITH CARON
	0x1E96: {"\u1E96", "\u0048\u0331", "\u0048\u0331"},             // LATIN SMALL LETTER H WITH LINE BELOW
	0x1E97: {"\u1E97", "\u0054\u0308", "\u0054\u0308"},             // LATIN SMALL LETTER T WITH DIAERESIS
	0x1E98: {"\u1E98", "\u0057\u030A", "\u0057\u030A"},             // LATIN SMALL LETTER W WITH RING ABOVE
	0x1E99: {"\u1E99", "\u0059\u030A", "\u0059\u030A"},             // LATIN SMALL LETTER Y WITH RING ABOVE
	0x1E9A: {"\u1E9A", "\u0041\u02BE", "\u0041\u02BE"},             // LATIN SMALL LETTER A WITH RIGHT HALF RING
	0x1F50: {"\u1F50", "\u03A5\u0313", "\u03A5\u0313"},             // GREEK SMALL LETTER UPSILON WITH PSILI
	0x1F52: {"\u1F52", "\u03A5\u0313\u0300", "\u03A5\u0313\u0300"}, // GREEK SMALL LETTER UPSILON WITH PSILI AND VARIA
	0x1F54: {"\u1F54", "\u03A5\u0313\u0301", "\u03A5\u0313\u0301"}, // GREEK SMALL LETTER UPSILON WITH PSILI AND OXIA
	0x1F56: {"\u1F56", "\u03A5\u0313\u0342", "\u03A5\u0313\u0342"}, // GREEK SMALL LETTER UPSILON WITH PSILI AND PERISPOMENI
	0x1FB6: {"\u1FB6", "\u0391\u0342", "\u0391\u0342"},             // GREEK SMALL LETTER ALPHA WITH PERISPOMENI
	0x1FC6: {"\u1FC6", "\u0397\u0342", "\u0397\u0342"},             // GREEK SMALL LETTER ETA WITH PERISPOMENI
	0x1FD2: {"\u1FD2", "\u0399\u0308\u0300", "\u0399\u0308\u0300"}, // GREEK SMALL LETTER IOTA WITH DIALYTIKA AND VARIA
	0x1FD3: {"\u1FD3", "\u0399\u0308\u0301", "\u0399\u0308\u0301"}, // GREEK SMALL LETTER IOTA WITH DIALYTIKA AND OXIA
	0x1FD6: {"\u1FD6", "\u0399\u0342", "\u0399\u0342"},             // GREEK SMALL LETTER IOTA WITH PERISPOMENI
	0x1FD7: {"\u1FD7", "\u0399\u0308\u0342", "\u0399\u0308\u0342"}, // GREEK SMALL LETTER IOTA WITH DIALYTIKA AND PERISPOMENI
	0x1FE2: {"\u1FE2", "\u03A5\u0308\u0300", "\u03A5\u0308\u0300"}, // GREEK SMALL LETTER UPSILON WITH DIALYTIKA AND VARIA
	0x1FE3: {"\u1FE3", "\u03A5\u0308\u0301", "\u03A5\u0308\u0301"}, // GREEK SMALL LETTER UPSILON WITH DIALYTIKA AND OXIA
	0x1FE4: {"\u1FE4", "\u03A1\u0313", "\u03A1\u0313"},             // GREEK SMALL LETTER RHO WITH PSILI
	0x1FE6: {"\u1FE6", "\u03A5\u0342", "\u03A5\u0342"},             // GREEK SMALL LETTER UPSILON WITH PERISPOMENI
	0x1FE7: {"\u1FE7", "\u03A5\u0308\u0342", "\u03A5\u0308\u0342"}, // GREEK SMALL LETTER UPSILON WITH DIALYTIKA AND PERISPOMENI
	0x1FF6: {"\u1FF6", "\u03A9\u0342", "\u03A9\u0342"},             // GREEK SMALL LETTER OMEGA WITH PERISPOMENI
	0x1F80: {"\u1F80", "\u1F88", "\u1F08\u0399"},                   // GREEK SMALL LETTER ALPHA WITH PSILI AND YPOGEGRAMMENI
	0x1F81: {"\u1F81", "\u1F89", "\u1F09\u0399"},                   // GREEK SMALL LETTER ALPHA WITH DASIA AND YPOGEGRAMMENI
	0x1F82: {"\u1F82", "\u1F8A", "\u1F0A\u0399"},                   // GREEK SMALL LETTER ALPHA WITH PSILI AND VARIA AND YPOGEGRAMMENI
	0x1F83: {"\u1F83", "\u1F8B", "\u1F0B\u0399"},                   // GREEK SMALL LETTER ALPHA WITH DASIA AND VARIA AND YPOGEGRAMMENI
	0x1F84: {"\u1F84", "\u1F8C", "\u1F0C\u0399"},                   // GREEK SMALL LETTER ALPHA WITH PSILI AND OXIA AND YPOGEGRAMMENI
	0x1F85: {"\u1F85", "\u1F8D", "\u1F0D\u0399"},                   // GREEK SMALL LETTER ALPHA WITH DASIA AND OXIA AND YPOGEGRAMMENI
	0x1F86: {"\u1F86", "\u1F8E", "\u1F0E\u0399"},                   // GREEK SMALL LETTER ALPHA WITH PSILI AND PERISPOMENI AND YPOGEGRAMMENI
	0x1F87: {"\u1F87", "\u1F8F", "\u1F0F\u0399"},                   // GREEK SMALL LETTER ALPHA WITH DASIA AND PERISPOMENI AND YPOGEGRAMMENI
	0x1F88: {"\u1F80", "\u1F88", "\u1F08\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH PSILI AND PROSGEGRAMMENI
	0x1F89: {"\u1F81", "\u1F89", "\u1F09\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH DASIA AND PROSGEGRAMMENI
	0x1F8A: {"\u1F82", "\u1F8A", "\u1F0A\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH PSILI AND VARIA AND PROSGEGRAMMENI
	0x1F8B: {"\u1F83", "\u1F8B", "\u1F0B\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH DASIA AND VARIA AND PROSGEGRAMMENI
	0x1F8C: {"\u1F84", "\u1F8C", "\u1F0C\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH PSILI AND OXIA AND PROSGEGRAMMENI
	0x1F8D: {"\u1F85", "\u1F8D", "\u1F0D\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH DASIA AND OXIA AND PROSGEGRAMMENI
	0x1F8E: {"\u1F86", "\u1F8E", "\u1F0E\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH PSILI AND PERISPOMENI AND PROSGEGRAMMENI
	0x1F8F: {"\u1F87", "\u1F8F", "\u1F0F\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH DASIA AND PERISPOMENI AND PROSGEGRAMMENI
	0x1F90: {"\u1F90", "\u1F98", "\u1F28\u0399"},                   // GREEK SMALL LETTER ETA WITH PSILI AND YPOGEGRAMMENI
	0x1F91: {"\u1F91", "\u1F99", "\u1F29\u0399"},                   // GREEK SMALL LETTER ETA WITH DASIA AND YPOGEGRAMMENI
	0x1F92: {"\u1F92", "\u1F9A", "\u1F2A\u0399"},                   // GREEK SMALL LETTER ETA WITH PSILI AND VARIA AND YPOGEGRAMMENI
	0x1F93: {"\u1F93", "\u1F9B", "\u1F2B\u0399"},                   // GREEK SMALL LETTER ETA WITH DASIA AND VARIA AND YPOGEGRAMMENI
	0x1F94: {"\u1F94", "\u1F9C", "\u1F2C\u0399"},                   // GREEK SMALL LETTER ETA WITH PSILI AND OXIA AND YPOGEGRAMMENI
	0x1F95: {"\u1F95", "\u1F9D", "\u1F2D\u0399"},                   // GREEK SMALL LETTER ETA WITH DASIA AND OXIA AND YPOGEGRAMMENI
	0x1F96: {"\u1F96", "\u1F9E", "\u1F2E\u0399"},                   // GREEK SMALL LETTER ETA WITH PSILI AND PERISPOMENI AND YPOGEGRAMMENI
	0x1F97: {"\u1F97", "\u1F9F", "\u1F2F\u0399"},                   // GREEK SMALL LETTER ETA WITH DASIA AND PERISPOMENI AND YPOGEGRAMMENI
	0x1F98: {"\u1F90", "\u1F98", "\u1F28\u0399"},                   // GREEK CAPITAL LETTER ETA WITH PSILI AND PROSGEGRAMMENI
	0x1F99: {"\u1F91", "\u1F99", "\u1F29\u0399"},                   // GREEK CAPITAL LETTER ETA WITH DASIA AND PROSGEGRAMMENI
	0x1F9A: {"\u1F92", "\u1F9A", "\u1F2A\u0399"},                   // GREEK CAPITAL LETTER ETA WITH PSILI AND VARIA AND PROSGEGRAMMENI
	0x1F9B: {"\u1F93", "\u1F9B", "\u1F2B\u0399"},                   // GREEK CAPITAL LETTER ETA WITH DASIA AND VARIA AND PROSGEGRAMMENI
	0x1F9C: {"\u1F94", "\u1F9C", "\u1F2C\u0399"},                   // GREEK CAPITAL LETTER ETA WITH PSILI AND OXIA AND PROSGEGRAMMENI
	0x1F9D: {"\u1F95", "\u1F9D", "\u1F2D\u0399"},                   // GREEK CAPITAL LETTER ETA WITH DASIA AND OXIA AND PROSGEGRAMMENI
	0x1F9E: {"\u1F96", "\u1F9E", "\u1F2E\u0399"},                   // GREEK CAPITAL LETTER ETA WITH PSILI AND PERISPOMENI AND PROSGEGRAMMENI
	0x1F9F: {"\u1F97", "\u1F9F", "\u1F2F\u0399"},                   // GREEK CAPITAL LETTER ETA WITH DASIA AND PERISPOMENI AND PROSGEGRAMMENI
	0x1FA0: {"\u1FA0", "\u1FA8", "\u1F68\u0399"},                   // GREEK SMALL LETTER OMEGA WITH PSILI AND YPOGEGRAMMENI
	0x1FA1: {"\u1FA1", "\u1FA9", "\u1F69\u0399"},                   // GREEK SMALL LETTER OMEGA WITH DASIA AND YPOGEGRAMMENI
	0x1FA2: {"\u1FA2", "\u1FAA", "\u1F6A\u0399"},                   // GREEK SMALL LETTER OMEGA WITH PSILI AND VARIA AND YPOGEGRAMMENI
	0x1FA3: {"\u1FA3", "\u1FAB", "\u1F6B\u0399"},                   // GREEK SMALL LETTER OMEGA WITH DASIA AND VARIA AND YPOGEGRAMMENI
	0x1FA4: {"\u1FA4", "\u1FAC", "\u1F6C\u0399"},                   // GREEK SMALL LETTER OMEGA WITH PSILI AND OXIA AND YPOGEGRAMMENI
	0x1FA5: {"\u1FA5", "\u1FAD", "\u1F6D\u0399"},                   // GREEK SMALL LETTER OMEGA WITH DASIA AND OXIA AND YPOGEGRAMMENI
	0x1FA6: {"\u1FA6", "\u1FAE", "\u1F6E\u0399"},                   // GREEK SMALL LETTER OMEGA WITH PSILI AND PERISPOMENI AND YPOGEGRAMMENI
	0x1FA7: {"\u1FA7", "\u1FAF", "\u1F6F\u0399"},                   // GREEK SMALL LETTER OMEGA WITH DASIA AND PERISPOMENI AND YPOGEGRAMMENI
	0x1FA8: {"\u1FA0", "\u1FA8", "\u1F68\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH PSILI AND PROSGEGRAMMENI
	0x1FA9: {"\u1FA1", "\u1FA9", "\u1F69\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH DASIA AND PROSGEGRAMMENI
	0x1FAA: {"\u1FA2", "\u1FAA", "\u1F6A\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH PSILI AND VARIA AND PROSGEGRAMMENI
	0x1FAB: {"\u1FA3", "\u1FAB", "\u1F6B\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH DASIA AND VARIA AND PROSGEGRAMMENI
	0x1FAC: {"\u1FA4", "\u1FAC", "\u1F6C\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH PSILI AND OXIA AND PROSGEGRAMMENI
	0x1FAD: {"\u1FA5", "\u1FAD", "\u1F6D\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH DASIA AND OXIA AND PROSGEGRAMMENI
	0x1FAE: {"\u1FA6", "\u1FAE", "\u1F6E\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH PSILI AND PERISPOMENI AND PROSGEGRAMMENI
	0x1FAF: {"\u1FA7", "\u1FAF", "\u1F6F\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH DASIA AND PERISPOMENI AND PROSGEGRAMMENI
	0x1FB3: {"\u1FB3", "\u1FBC", "\u0391\u0399"},                   // GREEK SMALL LETTER ALPHA WITH YPOGEGRAMMENI
	0x1FBC: {"\u1FB3", "\u1FBC", "\u0391\u0399"},                   // GREEK CAPITAL LETTER ALPHA WITH PROSGEGRAMMENI
	0x1FC3: {"\u1FC3", "\u1FCC", "\u0397\u0399"},                   // GREEK SMALL LETTER ETA WITH YPOGEGRAMMENI
	0x1FCC: {"\u1FC3", "\u1FCC", "\u0397\u0399"},                   // GREEK CAPITAL LETTER ETA WITH PROSGEGRAMMENI
	0x1FF3: {"\u1FF3", "\u1FFC", "\u03A9\u0399"},                   // GREEK SMALL LETTER OMEGA WITH YPOGEGRAMMENI
	0x1FFC: {"\u1FF3", "\u1FFC", "\u03A9\u0399"},                   // GREEK CAPITAL LETTER OMEGA WITH PROSGEGRAMMENI
	0x1FB2: {"\u1FB2", "\u1FBA\u0345", "\u1FBA\u0399"},             // GREEK SMALL LETTER ALPHA WITH VARIA AND YPOGEGRAMMENI
	0x1FB4: {"\u1FB4", "\u0386\u0345", "\u0386\u0399"},             // GREEK SMALL LETTER ALPHA WITH OXIA AND YPOGEGRAMMENI
	0x1FC2: {"\u1FC2", "\u1FCA\u0345", "\u1FCA\u0399"},             // GREEK SMALL LETTER ETA WITH VARIA AND YPOGEGRAMMENI
	0x1FC4: {"\u1FC4", "\u0389\u0345", "\u0389\u0399"},             // GREEK SMALL LETTER ETA WITH OXIA AND YPOGEGRAMMENI
	0x1FF2: {"\u1FF2", "\u1FFA\u0345", "\u1FFA\u0399"},             // GREEK SMALL LETTER OMEGA WITH VARIA AND YPOGEGRAMMENI
	0x1FF4: {"\u1FF4", "\u038F\u0345", "\u038F\u0399"},             // GREEK SMALL LETTER OMEGA WITH OXIA AND YPOGEGRAMMENI
	0x1FB7: {"\u1FB7", "\u0391\u0342\u0345", "\u0391\u0342\u0399"}, // GREEK SMALL LETTER ALPHA WITH PERISPOMENI AND YPOGEGRAMMENI
	0x1FC7: {"\u1FC7", "\u0397\u0342\u0345", "\u0397\u0342\u0399"}, // GREEK SMALL LETTER ETA WITH PERISPOMENI AND YPOGEGRAMMENI
	0x1FF7: {"\u1FF7", "\u03A9\u0342\u0345", "\u03A9\u0342\u0399"}, // GREEK SMALL LETTER OMEGA WITH PERISPOMENI AND YPOGEGRAMMENI
}

// The characters of Word_Break MidLetter, MidNumLet and Single_Quote (WordBreakProperty.txt of Unicode 17.0.0), which are case-ignorable
// beside the general categories Go's tables give
var wordBreakIgnorable = []rune{0x0027, 0x002E, 0x003A, 0x00B7, 0x0387, 0x055F, 0x05F4, 0x2018, 0x2019, 0x2024, 0x2027, 0xFE13, 0xFE52,
	0xFE55, 0xFF07, 0xFF0E, 0xFF1A}

// Unicode's Lowercase property: Ll and Other_Lowercase
func isLowercase(r rune) bool {
	return unicode.IsLower(r) || unicode.Is(unicode.Other_Lowercase, r)
}

// Unicode's Uppercase property: Lu and Other_Uppercase
func isUppercase(r rune) bool {
	return unicode.IsUpper(r) || unicode.Is(unicode.Other_Uppercase, r)
}

// Unicode's Cased property (definition D135): Lowercase, Uppercase or Lt
func isCased(r rune) bool {
	return isLowercase(r) || isUppercase(r) || unicode.IsTitle(r)
}

// Unicode's Case_Ignorable property (definition D136): Word_Break MidLetter, MidNumLet or Single_Quote, or general category Mn, Me, Cf,
// Lm or Sk
func isCaseIgnorable(r rune) bool {
	for _, c := range wordBreakIgnorable {
		if r == c {
			return true
		}
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}

// Writes the full uppercase of a character
func writeUpper(b *strings.Builder, r rune) {
	if m, ok := specialCasing[r]; ok {
		b.WriteString(m[2])
		return
	}
	b.WriteRune(unicode.ToUpper(r))
}

// Writes the full titlecase of a character
func writeTitle(b *strings.Builder, r rune) {
	if m, ok := specialCasing[r]; ok {
		b.WriteString(m[1])
		return
	}
	b.WriteRune(unicode.ToTitle(r))
}

// Writes the full lowercase of the character at i, a capital sigma written final when the characters around it make it so
func writeLower(b *strings.Builder, runes []rune, i int) {
	r := runes[i]
	if r == 'Σ' {
		b.WriteRune(sigma(runes, i))
		return
	}
	if m, ok := specialCasing[r]; ok {
		b.WriteString(m[0])
		return
	}
	b.WriteRune(unicode.ToLower(r))
}

// The lowercase of the capital sigma at i, as handle_capital_sigma gives it: final when a cased character stands before it and none
// after it, case-ignorable characters passed over on both sides
func sigma(runes []rune, i int) rune {
	j := i - 1
	for j >= 0 && isCaseIgnorable(runes[j]) {
		j--
	}
	final := j >= 0 && isCased(runes[j])
	if final && i+1 < len(runes) {
		j = i + 1
		for j < len(runes) && isCaseIgnorable(runes[j]) {
			j++
		}
		final = j == len(runes) || !isCased(runes[j])
	}
	if final {
		return 'ς'
	}
	return 'σ'
}

// Whether the text is ASCII alone, whose case Python maps as Go's strings package does
func ascii(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Python's str.upper
func pyUpper(s string) string {
	if ascii(s) {
		return strings.ToUpper(s)
	}
	var b strings.Builder
	for _, r := range s {
		writeUpper(&b, r)
	}
	return b.String()
}

// Python's str.lower
func pyLower(s string) string {
	if ascii(s) {
		return strings.ToLower(s)
	}
	runes := []rune(s)
	var b strings.Builder
	for i := range runes {
		writeLower(&b, runes, i)
	}
	return b.String()
}

// Python's str.title: a character after a cased one lowercased, every other titlecased
func pyTitle(s string) string {
	runes := []rune(s)
	var b strings.Builder
	cased := false
	for i, r := range runes {
		if cased {
			writeLower(&b, runes, i)
		} else {
			writeTitle(&b, r)
		}
		cased = isCased(r)
	}
	return b.String()
}

// Python's str.capitalize: the first character titlecased, the rest lowercased
func pyCapitalize(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if i == 0 {
			writeTitle(&b, r)
		} else {
			writeLower(&b, runes, i)
		}
	}
	return b.String()
}

// Python's str.swapcase: uppercase lowercased, lowercase uppercased, the rest kept
func pySwapcase(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		switch {
		case isUppercase(r):
			writeLower(&b, runes, i)
		case isLowercase(r):
			writeUpper(&b, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// pyCasefold is Python's str.casefold: Unicode's full case folding, which does not depend on context.
func pyCasefold(s string) string {
	return cases.Fold().String(s)
}

// Python's str.islower: no uppercase or titlecase character, and a lowercase one
func pyIsLower(s string) bool {
	cased := false
	for _, r := range s {
		switch {
		case isUppercase(r) || unicode.IsTitle(r):
			return false
		case isLowercase(r):
			cased = true
		}
	}
	return cased
}

// Python's str.isupper: no lowercase or titlecase character, and an uppercase one
func pyIsUpper(s string) bool {
	cased := false
	for _, r := range s {
		switch {
		case isLowercase(r) || unicode.IsTitle(r):
			return false
		case isUppercase(r):
			cased = true
		}
	}
	return cased
}

// Python's str.istitle: every uppercase or titlecase character after an uncased one, every lowercase one after a cased one, and a cased
// character at all
func pyIsTitle(s string) bool {
	cased, previous := false, false
	for _, r := range s {
		switch {
		case isUppercase(r) || unicode.IsTitle(r):
			if previous {
				return false
			}
			previous, cased = true, true
		case isLowercase(r):
			if !previous {
				return false
			}
			previous, cased = true, true
		default:
			previous = false
		}
	}
	return cased
}
