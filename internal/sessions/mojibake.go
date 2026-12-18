package sessions

import (
	"slices"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/language"
)

// Code pages tried when repairing UTF-8 bytes decoded as single-byte encodings.
// Windows-1250 is tried after Windows-1252 because "à" (0xC3 0xA0) decodes in Windows-1250 as "Ă" + NBSP, which whitespace collapse would corrupt.
var mojibakePages = []*charmap.Charmap{charmap.Windows1252, charmap.Windows1250, charmap.ISO8859_1}

// Code pages tried after mojibakePages to reverse per-glyph UTF-8 byte spelling, adding Greek and Turkish for mixed-script replies.
var spellingPages = []*charmap.Charmap{charmap.Windows1253, charmap.Windows1254}

// repairMojibake restores UTF-8 bytes that were misdecoded through one of mojibakePages.
// If typed is non-nil, repairs are accepted only when every resulting non-ASCII rune exists in typed (preventing valid text like Romanian "Ăş" from turning into "ú").
func repairMojibake(text string, typed map[rune]bool) string {
	for _, page := range mojibakePages {
		raw, ok := encoded(text, page)
		if !ok || !utf8.Valid(raw) {
			continue
		}
		if repaired := string(raw); repaired != text && onlyTyped(repaired, typed) {
			return repaired
		}
	}
	return text
}

// encoded returns text encoded in page, or false if any rune cannot be represented.
func encoded(text string, page *charmap.Charmap) ([]byte, bool) {
	raw := make([]byte, 0, len(text))
	for _, r := range text {
		b, ok := page.EncodeRune(r)
		if !ok {
			return nil, false
		}
		raw = append(raw, b)
	}
	return raw, true
}

// onlyTyped reports whether every non-ASCII rune in text is present in typed (always true if typed is nil).
func onlyTyped(text string, typed map[rune]bool) bool {
	if typed == nil {
		return true
	}
	for _, r := range text {
		if r >= utf8.RuneSelf && !typed[r] {
			return false
		}
	}
	return true
}

// typedRunes returns the non-ASCII runes in source along with their upper- and lowercase forms for title case matching.
func typedRunes(source string) map[rune]bool {
	typed := map[rune]bool{}
	upper, lower := cases.Upper(language.Und), cases.Lower(language.Und)
	for _, r := range source {
		if r < utf8.RuneSelf {
			continue
		}
		typed[r] = true
		for _, form := range []string{upper.String(string(r)), lower.String(string(r))} {
			for _, c := range form {
				typed[c] = true
			}
		}
	}
	return typed
}

// spellings maps each high-byte glyph (0x80-0xFF) across mojibakePages and spellingPages to its candidate byte values in priority order.
var spellings = sync.OnceValue(func() map[rune][]byte {
	table := map[rune][]byte{}
	for _, page := range slices.Concat(mojibakePages, spellingPages) {
		for b := 0x80; b <= 0xff; b++ {
			glyph := page.DecodeByte(byte(b))
			if glyph == utf8.RuneError {
				continue
			}
			if !slices.Contains(table[glyph], byte(b)) {
				table[glyph] = append(table[glyph], byte(b))
			}
		}
	}
	return table
})

// decodeSpelled decodes glyphs into a single UTF-8 rune by trying candidate byte combinations in order.
func decodeSpelled(glyphs []rune) (rune, bool) {
	table := spellings()
	options := make([][]byte, len(glyphs))
	for i, glyph := range glyphs {
		if options[i] = table[glyph]; len(options[i]) == 0 {
			return 0, false
		}
	}
	at := make([]int, len(glyphs))
	raw := make([]byte, len(glyphs))
	for {
		for i, n := range at {
			raw[i] = options[i][n]
		}
		if utf8.Valid(raw) && utf8.RuneCount(raw) == 1 {
			r, _ := utf8.DecodeRune(raw)
			return r, true
		}
		i := len(at) - 1
		for ; i >= 0; i-- {
			if at[i]++; at[i] < len(options[i]) {
				break
			}
			at[i] = 0
		}
		if i < 0 {
			return 0, false
		}
	}
}

// repairSpelled restores typed characters where a model spelled out individual UTF-8 bytes as glyphs alongside valid text.
// Returns false if any remaining non-ASCII letter or symbol outside typed indicates unrecoverable corruption.
func repairSpelled(text string, typed map[rune]bool) (string, bool) {
	runes := []rune(text)
	out := make([]rune, 0, len(runes))
	repaired := false
	for i := 0; i < len(runes); {
		found := false
		for n := 2; n <= 4 && !found; n++ {
			if c, ok := decodeSpelled(runes[i:min(i+n, len(runes))]); ok && typed[c] {
				out = append(out, c)
				i += utf8.RuneLen(c)
				repaired, found = true, true
			}
		}
		if !found {
			out = append(out, runes[i])
			i++
		}
	}
	if !repaired {
		return text, true
	}
	for _, r := range out {
		if r >= utf8.RuneSelf && !typed[r] && (unicode.IsLetter(r) || unicode.IsSymbol(r)) {
			return "", false
		}
	}
	return string(out), true
}
