package pyast

import (
	_ "embed"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// CPython 3.14's Unicode data (Unicode 16.0), as its unicodedata module and str methods hold it, written by the generator
// pyast_unicode.py from the interpreter itself: one zstd frame of tab-separated text lines. The first line is "unicode" and the
// version; then "start", "continue" and "printable", each with the characters str.isidentifier accepts first in an identifier, the
// ones it accepts after the first and the ones str.isprintable accepts, as space-separated hexadecimal runs (lo-hi, or lo alone);
// then one "derived" line per prefix unicodedata.lookup derives names from (the prefix, then the characters it names the same
// way); then a line of a hexadecimal code point and a name for every other name lookup takes for one character, the aliases
// included. The Hangul syllables are built from their jamo, and the named sequences, which a \N{...} escape refuses, are absent.
// The data stands in for the tables of Go's unicode package and golang.org/x/text/unicode/runenames, whose Unicode version is the
// toolchain's (17.0 for Go 1.27) and not the 16.0 of CPython 3.14
//
//go:embed unicode.zst
var unicodeData []byte

// A run of code points [lo, hi]
type runeRange struct{ lo, hi rune }

// The characters a prefix of unicodedata.lookup names: the prefix and the code point in upper case hexadecimal
type derivedNames struct {
	prefix string
	runes  []runeRange
}

// CPython 3.14's Unicode data, read from unicodeData
type unicodeTables struct {
	version   string
	start     []runeRange // the characters an identifier may start with (XID_Start and _)
	cont      []runeRange // the characters an identifier may hold after its first (XID_Continue)
	printable []runeRange // the characters str.isprintable accepts
	derived   []derivedNames
	names     map[string]rune // every other name lookup accepts, in upper case, by its character
}

// CPython's Unicode data, read on first use. A frame that does not decode leaves every table empty, which the package's test
// TestUnicodeData refuses
var tables = sync.OnceValue(func() *unicodeTables {
	t := &unicodeTables{names: map[string]rune{}}
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return t
	}
	defer decoder.Close()
	text, err := decoder.DecodeAll(unicodeData, nil)
	if err != nil {
		return t
	}
	for line := range strings.Lines(string(text)) {
		head, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		switch head {
		case "unicode":
			t.version = rest
		case "start":
			t.start = parseRanges(rest)
		case "continue":
			t.cont = parseRanges(rest)
		case "printable":
			t.printable = parseRanges(rest)
		case "derived":
			prefix, runs, _ := strings.Cut(rest, "\t")
			t.derived = append(t.derived, derivedNames{prefix: prefix, runes: parseRanges(runs)})
		default:
			if r, err := strconv.ParseUint(head, 16, 32); err == nil {
				t.names[rest] = rune(r)
			}
		}
	}
	return t
})

// The runs of a space-separated list of hexadecimal code points and lo-hi runs
func parseRanges(s string) []runeRange {
	var out []runeRange
	for field := range strings.FieldsSeq(s) {
		lo, hi, isRun := strings.Cut(field, "-")
		l, err := strconv.ParseUint(lo, 16, 32)
		if err != nil {
			continue
		}
		h := l
		if isRun {
			if h, err = strconv.ParseUint(hi, 16, 32); err != nil {
				continue
			}
		}
		out = append(out, runeRange{rune(l), rune(h)})
	}
	return out
}

// Whether r lies in one of the sorted runs
func inRanges(runs []runeRange, r rune) bool {
	i := sort.Search(len(runs), func(i int) bool { return runs[i].hi >= r })
	return i < len(runs) && runs[i].lo <= r
}

// Whether r may start a Python identifier, as str.isidentifier reads it (XID_Start, or _)
func xidStart(r rune) bool {
	if r < 0x80 {
		return r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
	}
	return inRanges(tables().start, r)
}

// Whether r may continue a Python identifier, as str.isidentifier reads it (XID_Continue)
func xidContinue(r rune) bool {
	if r < 0x80 {
		return r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
	}
	return inRanges(tables().cont, r)
}

// Whether r is printable as str.isprintable reads it (CPython's Py_UNICODE_ISPRINTABLE)
func printable(r rune) bool {
	if r < 0x80 {
		return r >= ' ' && r < 0x7f
	}
	return inRanges(tables().printable, r)
}

// Code point of a name as \N{...} spells it, the letter case of its ASCII letters ignored, as unicodedata's _getcode finds it: a
// Hangul syllable built from its jamo names, a name derived from a prefix and a code point the prefix names (in upper or lower case
// hexadecimal of four to six digits and no leading 0), or a character name or alias. A name that starts with the Hangul or a
// derived prefix and does not spell one of its characters is unknown, as _getcode stops at the prefix
func lookupName(name string) (rune, bool) {
	upper := []byte(name)
	for i, c := range upper {
		if c >= 0x80 {
			return 0, false
		}
		if c >= 'a' && c <= 'z' {
			upper[i] = c - 'a' + 'A'
		}
	}
	key := string(upper)
	if rest, ok := strings.CutPrefix(key, "HANGUL SYLLABLE "); ok {
		return hangulSyllable(rest)
	}
	t := tables()
	for _, d := range t.derived {
		digits, ok := strings.CutPrefix(key, d.prefix)
		if !ok {
			continue
		}
		if len(digits) < 4 || len(digits) > 6 || digits[0] == '0' {
			return 0, false
		}
		v, err := strconv.ParseUint(digits, 16, 32)
		if err != nil || v > 0x10ffff || !inRanges(d.runes, rune(v)) {
			return 0, false
		}
		return rune(v), true
	}
	r, ok := t.names[key]
	return r, ok
}

// The short names of the leading consonants, vowels and trailing consonants that spell a Hangul syllable's name
var (
	jamoLead  = []string{"G", "GG", "N", "D", "DD", "R", "M", "B", "BB", "S", "SS", "", "J", "JJ", "C", "K", "T", "P", "H"}
	jamoVowel = []string{"A", "AE", "YA", "YAE", "EO", "E", "YEO", "YE", "O", "WA", "WAE", "OE", "YO", "U", "WEO", "WE", "WI", "YU", "EU",
		"YI", "I"}
	jamoTail = []string{"", "G", "GG", "GS", "N", "NJ", "NH", "D", "L", "LG", "LM", "LB", "LS", "LT", "LP", "LH", "M", "B", "BS", "S",
		"SS", "NG", "J", "C", "K", "T", "P", "H"}
)

// The Hangul syllable whose name after "HANGUL SYLLABLE " is s, in upper case: the longest lead, vowel and tail names in turn, which
// must spell s whole (unicodedata's find_syllable)
func hangulSyllable(s string) (rune, bool) {
	index := [3]int{}
	for k, jamo := range [3][]string{jamoLead, jamoVowel, jamoTail} {
		best, length := -1, -1
		for i, name := range jamo {
			if len(name) > length && strings.HasPrefix(s, name) {
				best, length = i, len(name)
			}
		}
		if best < 0 {
			return 0, false
		}
		index[k] = best
		s = s[length:]
	}
	if s != "" {
		return 0, false
	}
	return rune(0xac00 + (index[0]*len(jamoVowel)+index[1])*len(jamoTail) + index[2]), true
}
