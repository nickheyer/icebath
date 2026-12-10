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

// Code pages a model's UTF-8 bytes have come back through, in the order a repair tries them: à is C3 A0, which cp1250 reads as Ă and a
// no-break space that collapsing whitespace would then make for good
var mojibakePages = []*charmap.Charmap{charmap.Windows1252, charmap.Windows1250, charmap.ISO8859_1}

// Code pages whose glyphs a model spells UTF-8 bytes with, one glyph a byte: those above, then Greek and Turkish, as a reply can mix the
// glyphs of several
var spellingPages = slices.Concat(mojibakePages, []*charmap.Charmap{charmap.Windows1253, charmap.Windows1254})

// repairMojibake returns the text with its UTF-8 restored when it is UTF-8 read through one of the code pages, the text as it is otherwise.
// Both ways are strict, so ordinary accented text never turns into something else. With typed, the non-ASCII characters of the text the
// title was made from, a repair must give only characters the user typed: clean Romanian Ăş also reads as cp1250 bytes of ú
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

// The bytes of the text in the code page, false when a character of it has no byte there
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

// Whether every non-ASCII character of the text is one the user typed, always true without typed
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

// typedRunes returns the non-ASCII characters of the source with their upper and lower case forms in full, since a title may capitalize
// what the user typed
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

// spellings maps each glyph a UTF-8 byte from 0x80 up shows as in the spelling code pages to the bytes it spells, in the order first seen.
// A byte a code page leaves undefined spells nothing there
var spellings = sync.OnceValue(func() map[rune][]byte {
	table := map[rune][]byte{}
	for _, page := range spellingPages {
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

// decodeSpelled returns the one character whose UTF-8 bytes the glyphs spell, a glyph a byte, trying the bytes each glyph may spell in
// order, the last glyph's first. False when no combination makes exactly one character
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

// repairSpelled returns the text with each character the user typed put back where the model spelled out its UTF-8 bytes, which a model
// can do beside words it wrote whole, so a round trip of the whole text can't undo it. Only a character of typed counts as a repair, so
// text whose letters happen to spell UTF-8, such as Turkish İş, stays as it is. Once a repair shows the reply's bytes were damaged, a
// letter or symbol left that the user never typed is residue no repair reads, and false says to keep the title made from the user's words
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
