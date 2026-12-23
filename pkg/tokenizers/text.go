package tokenizers

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/unicode/norm"

	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/pattern"
)

// span records a byte range in the original input string.
type span struct{ a, b int }

// text tracks transformed text together with per-byte spans mapping back to the original input.
type text struct {
	s     string
	align []span
}

// newText wraps s with identity byte-level alignment spans.
func newText(s string) text {
	align := make([]span, len(s))
	for i := range align {
		align[i] = span{i, i + 1}
	}
	return text{s: s, align: align}
}

// slice returns the substring [a:b] with its aligned spans.
func (t text) slice(a, b int) text {
	return text{s: t.s[a:b], align: t.align[a:b]}
}

// origin returns the starting byte offset in the original input, or -1 if empty.
func (t text) origin() int {
	if len(t.align) == 0 {
		return -1
	}
	return t.align[0].a
}

// spanOf returns the combined input byte span for bytes [a:b], or a zero-width span at a when a >= b.
func (t text) spanOf(a, b int) span {
	if len(t.align) == 0 {
		return span{}
	}
	if a >= b {
		if a < len(t.align) {
			return span{t.align[a].a, t.align[a].a}
		}
		end := t.align[len(t.align)-1].b
		return span{end, end}
	}
	out := t.align[a]
	for _, s := range t.align[a+1 : b] {
		out.a, out.b = min(out.a, s.a), max(out.b, s.b)
	}
	return out
}

// builder constructs a transformed text while preserving input span alignments.
type builder struct {
	out   strings.Builder
	align []span
}

func (w *builder) add(s string, at span) {
	w.out.WriteString(s)
	for range len(s) {
		w.align = append(w.align, at)
	}
}

// keep copies bytes [a:b] from t along with their existing alignments.
func (w *builder) keep(t text, a, b int) {
	w.out.WriteString(t.s[a:b])
	w.align = append(w.align, t.align[a:b]...)
}

func (w *builder) done() text { return text{s: w.out.String(), align: w.align} }

// mapRunes transforms each rune with f while preserving input byte span alignment.
func (t text) mapRunes(f func(r rune) string) text {
	var w builder
	w.out.Grow(len(t.s))
	for i, r := range t.s {
		size := utf8.RuneLen(r)
		if size < 0 {
			size = 1
		}
		repl := f(r)
		if repl == string(r) {
			w.keep(t, i, i+size)
			continue
		}
		w.add(repl, t.spanOf(i, i+size))
	}
	return w.done()
}

// filter retains only runes for which keep returns true.
func (t text) filter(keep func(rune) bool) text {
	return t.mapRunes(func(r rune) string {
		if keep(r) {
			return string(r)
		}
		return ""
	})
}

// lower converts each rune to lowercase using full Unicode mapping (expanding U+0130 to "i\u0307").
func (t text) lower() text {
	return t.mapRunes(func(r rune) string {
		if r == 0x130 {
			return "i̇"
		}
		return string(unicode.ToLower(r))
	})
}

// normalForm applies Unicode normalization f while preserving segment-level input spans.
func (t text) normalForm(f norm.Form) text {
	if f.IsNormalString(t.s) {
		return t
	}
	var w builder
	for at := 0; at < len(t.s); {
		n := f.NextBoundaryInString(t.s[at:], true)
		if n <= 0 {
			n = len(t.s) - at
		}
		segment := t.s[at : at+n]
		if out := f.String(segment); out == segment {
			w.keep(t, at, at+n)
		} else {
			w.add(out, t.spanOf(at, at+n))
		}
		at += n
	}
	return w.done()
}

// prepend inserts p before t, aligned to t's first rune.
func (t text) prepend(p string) text {
	if t.s == "" {
		return t
	}
	_, size := utf8.DecodeRuneInString(t.s)
	var w builder
	w.add(p, t.spanOf(0, size))
	w.keep(t, 0, len(t.s))
	return w.done()
}

// replace substitutes every match of p with content, aligned to the matched span.
func (t text) replace(p finder, content string) (text, error) {
	matches, err := p.find(t.s)
	if err != nil || len(matches) == 0 {
		return t, err
	}
	var w builder
	last := 0
	for _, m := range matches {
		w.keep(t, last, m[0])
		w.add(content, t.spanOf(m[0], m[1]))
		last = m[1]
	}
	w.keep(t, last, len(t.s))
	return w.done(), nil
}

// finder returns ordered, non-overlapping [start, end] byte match ranges in s.
type finder interface {
	find(s string) ([][2]int, error)
}

type runePattern func(rune) bool

func (p runePattern) find(s string) ([][2]int, error) {
	var out [][2]int
	for i, r := range s {
		if p(r) {
			out = append(out, [2]int{i, i + utf8.RuneLen(r)})
		}
	}
	return out, nil
}

type literalPattern string

func (p literalPattern) find(s string) ([][2]int, error) {
	if p == "" {
		return nil, nil
	}
	var out [][2]int
	for at := 0; ; {
		i := strings.Index(s[at:], string(p))
		if i < 0 {
			return out, nil
		}
		out = append(out, [2]int{at + i, at + i + len(p)})
		at += i + len(p)
	}
}

type regexPattern struct{ re *regexp2.Regexp }

func (p regexPattern) find(s string) ([][2]int, error) {
	return pattern.Find(p.re, s)
}

func compileRegex(expr string, dialect pattern.Dialect) (finder, error) {
	re, err := pattern.Compile(expr, dialect)
	if err != nil {
		return nil, fmt.Errorf("tokenizers: %w", err)
	}
	return regexPattern{re}, nil
}

// stretch represents a contiguous matched or unmatched substring range.
type stretch struct {
	a, b  int
	match bool
}

// partition splits s into alternating matched and unmatched stretches, flipping match flags when invert is true.
func partition(s string, p finder, invert bool) ([]stretch, error) {
	if s == "" {
		return nil, nil
	}
	matches, err := p.find(s)
	if err != nil {
		return nil, err
	}
	var out []stretch
	last := 0
	for _, m := range matches {
		if m[0] == m[1] {
			continue
		}
		if last != m[0] {
			out = append(out, stretch{last, m[0], invert})
		}
		out = append(out, stretch{m[0], m[1], !invert})
		last = m[1]
	}
	if last != len(s) {
		out = append(out, stretch{last, len(s), invert})
	}
	return out, nil
}

// behavior specifies how Split treats matched delimiters.
type behavior int

const (
	removed behavior = iota
	isolated
	contiguous
	mergedWithPrevious
	mergedWithNext
)

// behaviorOf parses a tokenizer.json split behavior name in PascalCase or snake_case.
func behaviorOf(name string) (behavior, error) {
	switch strings.ToLower(strings.ReplaceAll(name, "_", "")) {
	case "removed":
		return removed, nil
	case "isolated":
		return isolated, nil
	case "contiguous":
		return contiguous, nil
	case "mergedwithprevious":
		return mergedWithPrevious, nil
	case "mergedwithnext":
		return mergedWithNext, nil
	}
	return 0, fmt.Errorf("tokenizers: unsupported split behavior %q", name)
}

// split partitions t around matches of p and applies how to the matched stretches.
func (t text) split(p finder, invert bool, how behavior) ([]text, error) {
	stretches, err := partition(t.s, p, invert)
	if err != nil {
		return nil, err
	}
	var keep []stretch
	switch how {
	case removed:
		for _, s := range stretches {
			if !s.match {
				keep = append(keep, s)
			}
		}
	case isolated:
		keep = stretches
	case contiguous:
		previous := false
		for _, s := range stretches {
			if s.match && previous && len(keep) > 0 {
				keep[len(keep)-1].b = s.b
			} else {
				keep = append(keep, s)
			}
			previous = s.match
		}
	case mergedWithPrevious:
		previous := false
		for _, s := range stretches {
			if s.match && !previous && len(keep) > 0 {
				keep[len(keep)-1].b = s.b
			} else {
				keep = append(keep, s)
			}
			previous = s.match
		}
	case mergedWithNext:
		previous := false
		for i := len(stretches) - 1; i >= 0; i-- {
			s := stretches[i]
			if s.match && !previous && len(keep) > 0 {
				keep[len(keep)-1].a = s.a
			} else {
				keep = append(keep, s)
			}
			previous = s.match
		}
		slices.Reverse(keep)
	}
	out := make([]text, 0, len(keep))
	for _, s := range keep {
		out = append(out, t.slice(s.a, s.b))
	}
	return out, nil
}

func isSpace(r rune) bool { return unicode.IsSpace(r) }

// isPunct reports whether r is ASCII punctuation/symbol or Unicode punctuation.
func isPunct(r rune) bool {
	if r < 128 {
		return r >= '!' && r <= '/' || r >= ':' && r <= '@' || r >= '[' && r <= '`' || r >= '{' && r <= '~'
	}
	return unicode.IsPunct(r)
}

// isWord reports whether r is a Unicode regex word character (alphabetic, mark, digit, connector, or join control).
func isWord(r rune) bool {
	if r < 128 {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_'
	}
	return unicode.IsLetter(r) || unicode.Is(unicode.M, r) || unicode.Is(unicode.Nd, r) || unicode.Is(unicode.Pc, r) ||
		unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_Alphabetic, r) || unicode.Is(unicode.Other_Lowercase, r) ||
		unicode.Is(unicode.Other_Uppercase, r) || r == 0x200C || r == 0x200D
}

// byteRunes maps each byte to its GPT-2 byte-level Unicode rune (printable bytes unchanged, others mapped from U+0100), built on first
// use.
var byteRunes = sync.OnceValue(func() *[256]rune {
	var table [256]rune
	n := rune(0)
	for b := 0; b < 256; b++ {
		if b >= '!' && b <= '~' || b >= 0xA1 && b <= 0xAC || b >= 0xAE {
			table[b] = rune(b)
		} else {
			table[b] = 256 + n
			n++
		}
	}
	return &table
})

// runeBytes maps each GPT-2 byte-level Unicode rune back to its byte, built on first use.
var runeBytes = sync.OnceValue(func() map[rune]byte {
	m := make(map[rune]byte, 256)
	for b, r := range byteRunes() {
		m[r] = byte(b)
	}
	return m
})

// byteLevel maps each byte of t to its byte-level Unicode rune while keeping original byte alignments.
func (t text) byteLevel() text {
	var w builder
	w.out.Grow(len(t.s) * 2)
	runes := byteRunes()
	for i := 0; i < len(t.s); i++ {
		w.add(string(runes[t.s[i]]), t.align[i])
	}
	return w.done()
}

// newerMarks lists combining marks added after Unicode 9, excluded by StripAccents and BertNormalizer
// (matching tokenizers' tk-encode/src/utils/unicode.rs MARKS_ONLY_IN_UNICODE_17).
var newerMarks = [][2]rune{{0x7FD, 0x7FD}, {0x897, 0x89F}, {0x8CA, 0x8D3}, {0x9FE, 0x9FE}, {0xAFA, 0xAFF}, {0xB55, 0xB55}, {0xC04, 0xC04},
	{0xC3C, 0xC3C}, {0xCF3, 0xCF3}, {0xD00, 0xD00}, {0xD3B, 0xD3C}, {0xD81, 0xD81}, {0xEBA, 0xEBA}, {0xECE, 0xECE}, {0x1715, 0x1715},
	{0x180F, 0x180F}, {0x1ABF, 0x1ADD}, {0x1AE0, 0x1AEB}, {0x1CF7, 0x1CF7}, {0x1DF6, 0x1DFA}, {0xA82C, 0xA82C}, {0xA8FF, 0xA8FF},
	{0x10D24, 0x10D27}, {0x10D69, 0x10D6D}, {0x10EAB, 0x10EAC}, {0x10EFA, 0x10EFF}, {0x10F46, 0x10F50}, {0x10F82, 0x10F85},
	{0x11070, 0x11070}, {0x11073, 0x11074}, {0x110C2, 0x110C2}, {0x11145, 0x11146}, {0x111C9, 0x111C9}, {0x111CE, 0x111CF},
	{0x11241, 0x11241}, {0x1133B, 0x1133B}, {0x113B8, 0x113C0}, {0x113C2, 0x113C2}, {0x113C5, 0x113C5}, {0x113C7, 0x113CA},
	{0x113CC, 0x113D0}, {0x113D2, 0x113D2}, {0x113E1, 0x113E2}, {0x1145E, 0x1145E}, {0x1182C, 0x1183A}, {0x11930, 0x11935},
	{0x11937, 0x11938}, {0x1193B, 0x1193E}, {0x11940, 0x11940}, {0x11942, 0x11943}, {0x119D1, 0x119D7}, {0x119DA, 0x119E0},
	{0x119E4, 0x119E4}, {0x11A01, 0x11A0A}, {0x11A33, 0x11A39}, {0x11A3B, 0x11A3E}, {0x11A47, 0x11A47}, {0x11A51, 0x11A5B},
	{0x11A8A, 0x11A99}, {0x11B60, 0x11B67}, {0x11D31, 0x11D36}, {0x11D3A, 0x11D3A}, {0x11D3C, 0x11D3D}, {0x11D3F, 0x11D45},
	{0x11D47, 0x11D47}, {0x11D8A, 0x11D8E}, {0x11D90, 0x11D91}, {0x11D93, 0x11D97}, {0x11EF3, 0x11EF6}, {0x11F00, 0x11F01},
	{0x11F03, 0x11F03}, {0x11F34, 0x11F3A}, {0x11F3E, 0x11F42}, {0x11F5A, 0x11F5A}, {0x13440, 0x13440}, {0x13447, 0x13455},
	{0x1611E, 0x1612F}, {0x16F4F, 0x16F4F}, {0x16F7F, 0x16F87}, {0x16FE4, 0x16FE4}, {0x16FF0, 0x16FF1}, {0x1CF00, 0x1CF2D},
	{0x1CF30, 0x1CF46}, {0x1E08F, 0x1E08F}, {0x1E130, 0x1E136}, {0x1E2AE, 0x1E2AE}, {0x1E2EC, 0x1E2EF}, {0x1E4EC, 0x1E4EF},
	{0x1E5EE, 0x1E5EF}, {0x1E6E3, 0x1E6E3}, {0x1E6E6, 0x1E6E6}, {0x1E6EE, 0x1E6EF}, {0x1E6F5, 0x1E6F5}}

func newer(r rune) bool {
	i, _ := slices.BinarySearchFunc(newerMarks, r, func(m [2]rune, r rune) int {
		switch {
		case m[1] < r:
			return -1
		case m[0] > r:
			return 1
		}
		return 0
	})
	return i < len(newerMarks) && newerMarks[i][0] <= r && r <= newerMarks[i][1]
}

// combining reports whether r is a Unicode 9 combining mark removed by StripAccents.
func combining(r rune) bool {
	if r == 0x1CF2 || r == 0x1CF3 {
		return true
	}
	return unicode.Is(unicode.M, r) && !newer(r)
}

// nonspacing reports whether r is a Unicode 9 nonspacing mark removed by BertNormalizer.
func nonspacing(r rune) bool {
	return unicode.Is(unicode.Mn, r) && !newer(r)
}
