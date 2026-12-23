package redact

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Regexp2 helpers matching Python re semantics: left-to-right finditer, named/numbered group byte spans,
// fullmatch, and byte-span substitution. Unset MatchTimeout means regexp2 searches never time out.

// compiled returns an accessor that compiles source(expr) with the standard library on first use and returns the same regexp on
// every call.
func compiled(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(source(expr)) })
}

// source returns the text the standard library compiles for expr, which is also the regexp's String: a pattern opening with (?i)
// folds 'i' like Python re.IGNORECASE (pyCase).
func source(expr string) string {
	if strings.HasPrefix(expr, "(?i)") {
		return pyCase(expr)
	}
	return expr
}

// compiled2 returns an accessor that compiles expr with compile2 and options on first use and returns the same regexp on every
// call.
func compiled2(expr string, options regexp2.RegexOptions) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return compile2(expr, options) })
}

// compile2 compiles source2(expr, options) with regexp2 and options, panicking on an invalid pattern.
func compile2(expr string, options regexp2.RegexOptions) *regexp2.Regexp {
	return regexp2.MustCompile(source2(expr, options), options)
}

// source2 returns the text regexp2 compiles for expr with options, which is also the regexp's String: a case-insensitive pattern
// folds 'i' like Python re.IGNORECASE (pyCase).
func source2(expr string, options regexp2.RegexOptions) string {
	if options&regexp2.IgnoreCase != 0 {
		return pyCase(expr)
	}
	return expr
}

// each iterates over non-overlapping left-to-right matches of re in text until yield returns false.
func each(re *regexp2.Regexp, text string, yield func(m *regexp2.Match) bool) {
	for m, _ := re.FindStringMatch(text); m != nil; m, _ = re.FindNextMatch(m) {
		if !yield(m) {
			return
		}
	}
}

// sub replaces each match of re in text with fn(m), leaving bytes unchanged when fn returns the matched substring.
func sub(re *regexp2.Regexp, text string, fn func(m *regexp2.Match) string) string {
	var b strings.Builder
	last, changed := 0, false
	each(re, text, func(m *regexp2.Match) bool {
		out := fn(m)
		if out == m.String() {
			return true
		}
		start, length := m.ByteRange()
		b.WriteString(text[last:start])
		b.WriteString(out)
		last, changed = start+length, true
		return true
	})
	if !changed {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// whole pairs an unanchored regex with a full-string anchored twin compiled using identical options.
type whole struct {
	re, twin *regexp2.Regexp
}

// wholeOf compiles expr and a full-string anchored twin with options, panicking on invalid patterns.
func wholeOf(expr string, options ...regexp2.CompileOption) *whole {
	w := &whole{re: regexp2.MustCompile(expr, options...)}
	twin, err := regexp2.Compile(`\A(?:`+expr+`)\z`, options...)
	if err != nil {
		// Append a newline when expr ends with a free-spacing comment so it terminates before \z.
		twin = regexp2.MustCompile(`\A(?:`+expr+"\n)\\z", options...)
	}
	w.twin = twin
	return w
}

// full reports whether w matches the entire string s.
func full(w *whole, s string) bool {
	matched, _ := w.twin.MatchString(s)
	return matched
}

// group returns the text and byte span of named or numbered capture group name in m, or ("", -1, -1) if unmatched.
func group(m *regexp2.Match, name string) (string, int, int) {
	g := m.GroupByName(name)
	if g == nil {
		if n, err := strconv.Atoi(name); err == nil {
			g = m.GroupByNumber(n)
		}
	}
	if g == nil || len(g.Captures) == 0 {
		return "", -1, -1
	}
	start, length := g.ByteRange()
	return g.String(), start, start + length
}

// pyCase rewrites expr so IgnoreCase/(?i) folds 'i' and 'I' to include Turkish 'ı' (U+0131) and 'İ' (U+0130),
// matching Python re.IGNORECASE. Escapes, group names, conditions, comments, and (?-i:...) groups stay unchanged.
func pyCase(expr string) string {
	const turkish = `\x{131}\x{130}`
	var b strings.Builder
	folds := []bool{true}
	for i := 0; i < len(expr); {
		fold := folds[len(folds)-1]
		switch c := expr[i]; c {
		case '\\':
			end := caseEscapeEnd(expr, i)
			if r, _ := caseClassChar(expr, i); fold && (r == 'i' || r == 'I') {
				b.WriteString(`[iI` + turkish + `]`)
			} else {
				b.WriteString(expr[i:end])
			}
			i = end
		case '[':
			end := caseClassEnd(expr, i)
			if end >= len(expr) {
				b.WriteString(expr[i:])
				return b.String()
			}
			body := expr[i:end]
			if fold && caseClassHoldsI(expr[i+1:end]) {
				// Insert extra letters before a trailing literal '-' so it does not turn into a range.
				if caseClassEndsInHyphen(expr[i+1 : end]) {
					body = body[:len(body)-1] + turkish + "-"
				} else {
					body += turkish
				}
			}
			b.WriteString(body)
			b.WriteByte(']')
			i = end + 1
		case '(':
			end, next, opens := caseGroupHead(expr, i, fold)
			b.WriteString(expr[i:end])
			if opens {
				folds = append(folds, next)
			} else {
				folds[len(folds)-1] = next
			}
			i = end
		case ')':
			if len(folds) > 1 {
				folds = folds[:len(folds)-1]
			}
			b.WriteByte(c)
			i++
		case 'i', 'I':
			if fold {
				b.WriteString(`[iI` + turkish + `]`)
			} else {
				b.WriteByte(c)
			}
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// caseAfter returns the byte offset immediately after the first occurrence of c at or after from, or len(expr).
func caseAfter(expr string, from int, c byte) int {
	if from >= len(expr) {
		return len(expr)
	}
	if k := strings.IndexByte(expr[from:], c); k >= 0 {
		return from + k + 1
	}
	return len(expr)
}

// caseEscapeEnd returns the end offset of an escape sequence starting at byte i.
func caseEscapeEnd(expr string, i int) int {
	if i+1 >= len(expr) {
		return len(expr)
	}
	j := i + 2
	switch expr[i+1] {
	case 'x':
		if j < len(expr) && expr[j] == '{' {
			return caseAfter(expr, j, '}')
		}
		return min(j+2, len(expr))
	case 'u':
		return min(j+4, len(expr))
	case 'p', 'P':
		if j < len(expr) && expr[j] == '{' {
			return caseAfter(expr, j, '}')
		}
		return min(j+1, len(expr))
	case 'k':
		if j < len(expr) {
			switch expr[j] {
			case '<':
				return caseAfter(expr, j+1, '>')
			case '\'':
				return caseAfter(expr, j+1, '\'')
			case '{':
				return caseAfter(expr, j+1, '}')
			}
		}
	}
	_, size := utf8.DecodeRuneInString(expr[i+1:])
	return i + 1 + size
}

// caseClassChar parses one literal character or escape at byte k inside a pattern or character class,
// returning -1 for multi-character classes like \d, \p{L}, or POSIX classes.
func caseClassChar(expr string, k int) (rune, int) {
	if strings.HasPrefix(expr[k:], "[:") {
		if e := strings.Index(expr[k+2:], ":]"); e >= 0 {
			return -1, k + 2 + e + 2
		}
	}
	if expr[k] != '\\' {
		r, size := utf8.DecodeRuneInString(expr[k:])
		return r, k + size
	}
	end := caseEscapeEnd(expr, k)
	if k+1 >= len(expr) {
		return -1, end
	}
	switch e := expr[k+1]; {
	case e == 'x' || e == 'u':
		if v, err := strconv.ParseUint(strings.Trim(expr[k+2:end], "{}"), 16, 32); err == nil {
			return rune(v), end
		}
		return -1, end
	case e == 'n':
		return '\n', end
	case e == 't':
		return '\t', end
	case e == 'r':
		return '\r', end
	case e == 'f':
		return '\f', end
	case e == 'v':
		return '\v', end
	case e >= 'a' && e <= 'z' || e >= 'A' && e <= 'Z' || e >= '0' && e <= '9':
		return -1, end
	}
	r, _ := utf8.DecodeRuneInString(expr[k+1:])
	return r, end
}

// caseClassEnd returns the byte offset of the closing ']' for a character class starting at i, or len(expr).
func caseClassEnd(expr string, i int) int {
	k := i + 1
	if k < len(expr) && expr[k] == '^' {
		k++
	}
	if k < len(expr) && expr[k] == ']' {
		k++
	}
	for k < len(expr) && expr[k] != ']' {
		_, k = caseClassChar(expr, k)
	}
	return k
}

// caseClassHoldsI reports whether character class body matches 'i' or 'I' directly or via a range.
func caseClassHoldsI(body string) bool {
	body = strings.TrimPrefix(body, "^")
	for k := 0; k < len(body); {
		c, next := caseClassChar(body, k)
		if c >= 0 && next+1 < len(body) && body[next] == '-' {
			if d, after := caseClassChar(body, next+1); d >= 0 {
				if c <= 'I' && 'I' <= d || c <= 'i' && 'i' <= d {
					return true
				}
				k = after
				continue
			}
		}
		if c == 'i' || c == 'I' {
			return true
		}
		k = next
	}
	return false
}

// caseClassEndsInHyphen reports whether character class body ends with a literal trailing '-'.
func caseClassEndsInHyphen(body string) bool {
	body = strings.TrimPrefix(body, "^")
	for k := 0; k < len(body); {
		c, next := caseClassChar(body, k)
		if c >= 0 && next+1 < len(body) && body[next] == '-' {
			if d, after := caseClassChar(body, next+1); d >= 0 {
				k = after
				continue
			}
		}
		if next == len(body) && next-k == 1 && body[k] == '-' {
			return true
		}
		k = next
	}
	return false
}

// caseGroupHead parses a '(' group header at byte i, returning its end offset, active case-folding state,
// and whether it pushes a new group onto the folding stack.
func caseGroupHead(expr string, i int, fold bool) (int, bool, bool) {
	if !strings.HasPrefix(expr[i:], "(?") {
		return i + 1, fold, true
	}
	j := i + 2
	if j >= len(expr) {
		return j, fold, true
	}
	switch expr[j] {
	case '#':
		return caseAfter(expr, j, ')'), fold, false
	case ':', '=', '!', '>':
		return j + 1, fold, true
	case '<':
		if j+1 < len(expr) && (expr[j+1] == '=' || expr[j+1] == '!') {
			return j + 2, fold, true
		}
		return caseAfter(expr, j+1, '>'), fold, true
	case 'P':
		// (?P=name) is a backreference rather than a group opener.
		if j+1 < len(expr) && expr[j+1] == '=' {
			return caseAfter(expr, j, ')'), fold, false
		}
		return caseAfter(expr, j+1, '>'), fold, true
	case '\'':
		return caseAfter(expr, j+1, '\''), fold, true
	case '(':
		// Lookaround conditions open an inner group parsed on the next iteration; named/numbered conditions are skipped.
		if j+1 < len(expr) && expr[j+1] == '?' {
			return j, fold, true
		}
		return caseAfter(expr, j, ')'), fold, true
	}
	next, on := fold, true
	for ; j < len(expr); j++ {
		switch c := expr[j]; {
		case c == '-':
			on = false
		case c == '+':
			on = true
		case c == 'i' || c == 'I':
			next = on
		case c == ':':
			return j + 1, next, true
		case c == ')':
			return j + 1, next, false
		case (c < 'a' || c > 'z') && (c < 'A' || c > 'Z'):
			return j, fold, true
		}
	}
	return j, fold, true
}

// runes pre-decodes text to runes with byte offsets for repeated resume searches.
type runes struct {
	text string
	r    []rune
	// Byte offset of each rune in text, plus trailing len(text).
	at []int
}

// textRunes decodes text into runes with byte offsets, treating invalid UTF-8 bytes as individual runes like regexp2.
func textRunes(text string) *runes {
	s := &runes{text: text, r: make([]rune, 0, len(text)), at: make([]int, 0, len(text)+1)}
	for i, c := range text {
		s.r = append(s.r, c)
		s.at = append(s.at, i)
	}
	s.at = append(s.at, len(text))
	return s
}

// runeText builds a runes index directly from a rune slice.
func runeText(r []rune) *runes {
	s := &runes{r: r, at: make([]int, 0, len(r)+1)}
	var b strings.Builder
	for _, c := range r {
		s.at = append(s.at, b.Len())
		b.WriteRune(c)
	}
	s.at = append(s.at, b.Len())
	s.text = b.String()
	return s
}

// find returns the first match of re at or after rune index from while keeping preceding runes visible to lookbehinds.
func (s *runes) find(re *regexp2.Regexp, from int) *regexp2.Match {
	if from > len(s.r) {
		return nil
	}
	m, _ := re.FindRunesMatchStartingAt(s.r, from)
	return m
}

// slice returns the substring of text spanning rune indices [i, j).
func (s *runes) slice(i, j int) string {
	return s.text[s.at[i]:s.at[j]]
}

// span returns the byte offsets [start, end) for capture c.
func (s *runes) span(c *regexp2.Capture) (int, int) {
	return s.at[c.RuneIndex], s.at[c.RuneIndex+c.RuneLength]
}

// RE2 mode compiles \S, \W, \D and a negated POSIX class such as [:^alpha:] to explicit ranges that run to U+10FFFF, and a pattern
// can write such ranges itself. regexp2 walks a range like that rune by rune in two places while it compiles. Case-insensitive
// compilation adds the case equivalents of every rune of every range of a class, and deciding whether a set loop can be made atomic
// enumerates a positive set made only of ranges until it meets a rune the loop also takes, so one such class costs milliseconds.
// narrowRE2 rewrites a pattern compiled with regexp2.RE2 so neither walk meets such a range, and every match stays the same.

const (
	// re2WideSpan is how many runes the ranges of a class may cover before walking them rune by rune costs time worth saving.
	re2WideSpan = 0x800
	// re2Any matches every rune. regexp2 marks the set as every rune, so it never folds or enumerates it.
	re2Any = `[\s\S]`
	// re2Never matches no rune: the rune 0 less itself.
	re2Never = `[\x{0}-[\x{0}]]`
)

// re2Scope is the inline option state at a point of an RE2 pattern.
type re2Scope struct {
	fold, spaced bool
}

// re2Class is a bracketed class of an RE2 pattern as regexp2 scans it.
type re2Class struct {
	// end is the offset just past the closing ']'.
	end int
	neg bool
	// items are the members between the opening '[' or '^' and the subtraction, and sub is the subtraction from its '-' on, empty when
	// the class has none.
	items, sub string
	// adds are the ranges each member adds to the class, in the order regexp2 adds them, and cats is set when a member adds a Unicode
	// category instead.
	adds [][][2]rune
	cats bool
}

// re2Set follows the ranges regexp2 builds for a class while it scans it. Every addition is canonicalized: a positive set whose
// ranges leave a single gap away from the first rune turns into the negated gap (flipped), after which each addition widens the
// gap, and a positive set holding every rune is marked as such.
type re2Set struct {
	ranges                    [][2]rune
	negate, anything, flipped bool
}

// add adds ranges to s and canonicalizes it the way regexp2 does after adding them.
func (s *re2Set) add(ranges [][2]rune) {
	if s.anything {
		return
	}
	merged := append(slices.Clone(s.ranges), ranges...)
	slices.SortFunc(merged, func(a, b [2]rune) int { return int(a[0] - b[0]) })
	s.ranges = s.ranges[:0]
	for _, r := range merged {
		if n := len(s.ranges); n > 0 && r[0] <= s.ranges[n-1][1]+1 {
			s.ranges[n-1][1] = max(s.ranges[n-1][1], r[1])
			continue
		}
		s.ranges = append(s.ranges, r)
	}
	if !s.negate {
		switch n := len(s.ranges); {
		case n == 2 && s.ranges[0][0] == 0 && s.ranges[1][1] >= unicode.MaxRune:
			s.ranges, s.negate, s.flipped = [][2]rune{{s.ranges[0][1] + 1, s.ranges[1][0] - 1}}, true, true
		case n == 1 && s.ranges[0][0] == 0 && s.ranges[0][1] == unicode.MaxRune-1:
			s.ranges, s.negate, s.flipped = [][2]rune{{unicode.MaxRune, unicode.MaxRune}}, true, true
		case n == 1 && s.ranges[0][0] == 1 && s.ranges[0][1] >= unicode.MaxRune:
			s.ranges, s.negate, s.flipped = [][2]rune{{0, 0}}, true, true
		}
	}
	if !s.negate && len(s.ranges) == 1 && s.ranges[0][0] == 0 && s.ranges[0][1] >= unicode.MaxRune {
		s.anything = true
	}
}

// narrowRE2 returns expr, a pattern compiled with options in RE2 mode, rewritten so that compiling it walks no class rune by rune,
// with every match the same.
//
// Outside a class \S becomes [^\s] and \D becomes [^\d], or under case-insensitivity re2FoldedNonDigits. \W becomes [^\w], or under
// case-insensitivity [^0-9A-JL-RT-Z_a-jl-rt-z]: folding \W adds k, K, s and S, which U+212A and U+017F fold into, and folding that
// negated class adds nothing to the runes it leaves out. Folding \S only adds runes it holds already. A class goes through
// re2Class.narrowed. A pattern regexp2 would refuse comes back as it is, so it fails with the same error.
func narrowRE2(expr string, options regexp2.RegexOptions) string {
	if !strings.ContainsAny(expr, `\[`) {
		return expr
	}
	scopes := []re2Scope{{fold: options&regexp2.IgnoreCase != 0, spaced: options&regexp2.IgnorePatternWhitespace != 0}}
	var b strings.Builder
	for i := 0; i < len(expr); {
		scope := scopes[len(scopes)-1]
		switch c := expr[i]; {
		case strings.HasPrefix(expr[i:], "(?#"):
			end := strings.IndexByte(expr[i:], ')')
			if end < 0 {
				return expr
			}
			b.WriteString(expr[i : i+end+1])
			i += end + 1
		case scope.spaced && c == '#':
			end := strings.IndexByte(expr[i:], '\n')
			if end < 0 {
				end = len(expr) - i
			}
			b.WriteString(expr[i : i+end])
			i += end
		case c == '\\':
			end := re2EscapeEnd(expr, i)
			switch {
			case end == i+2 && expr[i+1] == 'D' && scope.fold:
				b.WriteString(re2FoldedNonDigits())
			case end == i+2 && (expr[i+1] == 'S' || expr[i+1] == 'D'):
				b.WriteString(`[^\` + strings.ToLower(expr[i+1:end]) + `]`)
			case end == i+2 && expr[i+1] == 'W' && scope.fold:
				b.WriteString(`[^0-9A-JL-RT-Z_a-jl-rt-z]`)
			case end == i+2 && expr[i+1] == 'W':
				b.WriteString(`[^\w]`)
			default:
				b.WriteString(expr[i:end])
			}
			i = end
		case c == '[':
			class, ok := scanRE2Class(expr, i)
			if !ok {
				return expr
			}
			b.WriteString(class.narrowed(expr[i:class.end], scope))
			i = class.end
		case c == '(':
			end, inner, opens, ok := re2GroupHead(expr, i, scope)
			if !ok {
				return expr
			}
			b.WriteString(expr[i:end])
			if opens {
				scopes = append(scopes, inner)
			} else {
				scopes[len(scopes)-1] = inner
			}
			i = end
		case c == ')':
			if len(scopes) > 1 {
				scopes = scopes[:len(scopes)-1]
			}
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// narrowed returns text, the class c describes, rewritten for scope so that compiling it walks no range rune by rune.
//
// The ranges come from following regexp2 through the scan (re2Set). A class with a category stays as it is: regexp2 enumerates no
// set holding a category, and its case-insensitive membership depends on category tables. So does a set regexp2 marks as every rune.
//
// Outside case-insensitivity only a positive set made of ranges is ever walked, by the atomic loop check. When such a set covers more
// than re2WideSpan runes the class becomes the negated class of the runes it leaves out, which regexp2 never enumerates.
//
// Under case-insensitivity regexp2 lowers the ranges of a bracketed class (a single rune becomes unicode.ToLower of it, and a range
// gains the lowercase images of its runes from regexp2's own table) and then adds the case orbit of every rune, walking every range.
// When the ranges are wide and leave out only runes of the zone of ASCII and the ECMAScript spaces, the class becomes the
// case-sensitive class of exactly the zone runes it matches: no image lands in that zone but the a to z of A to Z and the i of U+0130,
// so lowering and folding are both worked out exactly there. A class whose lowering or folding would turn it negated partway stays as
// it is, and so does one that leaves out runes elsewhere. A subtraction is kept in a lookahead, where regexp2 lowers it the same way.
// The case-sensitive group sits inside a non-capturing group, because regexp2 refuses an option group directly inside a conditional.
func (c re2Class) narrowed(text string, scope re2Scope) string {
	s := re2Set{negate: c.neg}
	for _, add := range c.adds {
		s.add(add)
	}
	if c.cats || s.anything || re2Count(s.ranges) <= re2WideSpan {
		return text
	}
	if !scope.fold {
		if s.negate || c.sub != "" {
			return text
		}
		return `[^` + re2Write(re2Complement(s.ranges)) + `]`
	}
	spaces, _ := re2Posix("space")
	known := func(r rune) bool { return r < 0x80 || re2Holds(spaces, r) }
	for _, span := range re2Complement(s.ranges) {
		if span[1]-span[0] > 0x80 || slices.ContainsFunc(re2Runes([][2]rune{span}), func(r rune) bool { return !known(r) }) {
			return text
		}
	}
	multi := func(r rune) bool {
		return slices.ContainsFunc(s.ranges, func(span [2]rune) bool { return span[0] < span[1] && span[0] <= r && r <= span[1] })
	}
	for _, span := range s.ranges {
		if span[0] == span[1] && !known(span[0]) && unicode.ToLower(span[0]) != span[0] {
			return text
		}
	}
	// base reports whether r is in the ranges once regexp2 turns each single rune into its lowercase, before it adds any image.
	base := func(r rune) bool {
		if !known(r) || multi(r) {
			return true
		}
		return slices.ContainsFunc(s.ranges, func(span [2]rune) bool { return span[0] == span[1] && unicode.ToLower(span[0]) == r })
	}
	// lowered reports whether r is in the ranges once regexp2 lowers them.
	lowered := func(r rune) bool {
		return base(r) || r >= 'a' && r <= 'z' && multi(r-('a'-'A')) || r == 'i' && multi(0x130)
	}
	// folded reports whether r is in the ranges once regexp2 lowers them and adds every case orbit.
	folded := func(r rune) bool {
		if lowered(r) {
			return true
		}
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if lowered(f) {
				return true
			}
		}
		return false
	}
	zone := re2Runes([][2]rune{{0, 0x7f}})
	for _, r := range re2Runes(spaces) {
		if r >= 0x80 {
			zone = append(zone, r)
		}
	}
	var outFolded []rune
	for _, r := range zone {
		if !folded(r) {
			outFolded = append(outFolded, r)
		}
		// Folding walks the ranges by index while every rune it adds is canonicalized in, so a rune that joins two ranges makes the
		// walk skip the range after them.
		if folded(r) && !lowered(r) && folded(r-1) && folded(r+1) {
			return text
		}
	}
	// A positive set without a subtraction turns negated at any canonicalization that leaves it one gap. Lowering canonicalizes
	// after every image it adds and folding after every rune, and every set in between holds base and lies within the folded set, so
	// a rune of base between the first and the last rune that stays out keeps two gaps open throughout.
	if !s.negate && c.sub == "" && (len(outFolded) == 0 || !re2Parted(outFolded, base)) {
		return text
	}
	lead := ""
	if c.sub != "" {
		lead = `(?=[\s\S` + c.sub + `])`
	}
	switch {
	case s.negate && len(outFolded) == 0:
		return re2Never
	case s.negate:
		return `(?:` + lead + `(?-i:[` + re2List(outFolded) + `]))`
	case len(outFolded) == 0 && c.sub == "":
		return re2Any
	case len(outFolded) == 0:
		return `[\s\S` + c.sub + `]`
	}
	return `(?:` + lead + `(?-i:[^` + re2List(outFolded) + `]))`
}

// re2FoldedNonDigits is what \D matches in RE2 mode under case-insensitivity, written as a case-sensitive class. regexp2 folds \D,
// the two ranges around the digits, by adding the case equivalents of every rune in order. The first one it adds, a for A,
// canonicalizes the set into the negated digits, and from then on every equivalent it adds is left out instead: every rune with a
// case orbit but a, whose only partner A came before the turn.
var re2FoldedNonDigits = sync.OnceValue(func() string {
	var cased [][2]rune
	for _, r := range strs.Folding() {
		switch n := len(cased); {
		case r == 'a':
		case n > 0 && cased[n-1][1] == r-1:
			cased[n-1][1] = r
		default:
			cased = append(cased, [2]rune{r, r})
		}
	}
	return `(?:(?-i:[^0-9` + re2Write(cased) + `]))`
})

// re2Parted reports whether a rune between the first and the last of runes, which are in order, is in.
func re2Parted(runes []rune, in func(rune) bool) bool {
	for r := runes[0] + 1; r < runes[len(runes)-1]; r++ {
		if in(r) {
			return true
		}
	}
	return false
}

// scanRE2Class scans the class whose '[' is at byte i of expr the way regexp2 does in RE2 mode, and reports false where regexp2
// would report an error.
func scanRE2Class(expr string, i int) (re2Class, bool) {
	var c re2Class
	k := i + 1
	if k < len(expr) && expr[k] == '^' {
		c.neg = true
		k++
	}
	start := k
	// cut finishes the class at the subtraction whose '-' is at byte dash and whose '[' is at byte open.
	cut := func(dash, open int) (re2Class, bool) {
		sub, ok := scanRE2Class(expr, open)
		if !ok || sub.end >= len(expr) || expr[sub.end] != ']' {
			return c, false
		}
		c.items, c.sub, c.end = expr[start:dash], expr[dash:sub.end], sub.end+1
		return c, true
	}
	// set adds the ranges of a named set, or the ranges it leaves out.
	set := func(ranges [][2]rune, negate bool) {
		if negate {
			ranges = re2Complement(ranges)
		}
		c.adds = append(c.adds, ranges)
	}
	inRange, dash := false, 0
	var prev rune
	for first := true; ; first = false {
		if k >= len(expr) {
			return c, false
		}
		at := k
		ch, translated := rune(expr[k]), false
		switch {
		case ch == ']' && !first:
			c.items, c.end = expr[start:k], k+1
			return c, true
		case ch == '\\':
			if k+1 >= len(expr) {
				return c, false
			}
			switch e := expr[k+1]; e {
			case 'd', 'D', 's', 'S', 'w', 'W':
				if inRange {
					return c, false
				}
				set(re2Shorthand(e), e < 'a')
				k += 2
				continue
			case 'p', 'P':
				end, ok := re2PropertyEnd(expr, k+2)
				if !ok || inRange {
					return c, false
				}
				c.cats = true
				k = end
				continue
			case '-':
				c.adds = append(c.adds, [][2]rune{{'-', '-'}})
				k += 2
				continue
			}
			r, end, ok := re2ClassEscape(expr, k)
			if !ok {
				return c, false
			}
			ch, translated, k = r, true, end
		case ch == '[' && k+1 < len(expr) && expr[k+1] == ':' && !inRange:
			j := k + 2
			negate := len(expr)-j > 1 && expr[j] == '^'
			if negate {
				j++
			}
			name := j
			for j < len(expr) {
				r, size := utf8.DecodeRuneInString(expr[j:])
				if !re2WordRune(r) {
					break
				}
				j += size
			}
			ranges, ok := re2Posix(expr[name:j])
			if !ok {
				return c, false
			}
			// regexp2 adds the named set even when no ":]" closes it, and then reads the '[' as itself.
			if ranges == nil {
				c.cats = true
			} else {
				set(ranges, negate)
			}
			if strings.HasPrefix(expr[j:], ":]") {
				k = j + 2
				continue
			}
			k++
		default:
			r, size := utf8.DecodeRuneInString(expr[k:])
			ch, k = r, k+size
		}
		if inRange {
			inRange = false
			if ch == '[' && !translated && !first {
				c.adds = append(c.adds, [][2]rune{{prev, prev}})
				return cut(dash, at)
			}
			if prev > ch {
				return c, false
			}
			c.adds = append(c.adds, [][2]rune{{prev, ch}})
			continue
		}
		if k+1 < len(expr) && expr[k] == '-' && expr[k+1] != ']' {
			prev, inRange, dash = ch, true, k
			k++
			continue
		}
		if k < len(expr) && ch == '-' && !translated && expr[k] == '[' && !first {
			return cut(at, k)
		}
		c.adds = append(c.adds, [][2]rune{{ch, ch}})
	}
}

// re2EscapeEnd returns the offset just past the escape outside a class whose backslash is at byte i of expr: the backslash and one
// rune, or two runes for \cX.
func re2EscapeEnd(expr string, i int) int {
	if i+1 >= len(expr) {
		return len(expr)
	}
	_, size := utf8.DecodeRuneInString(expr[i+1:])
	end := i + 1 + size
	if expr[i+1] == 'c' && end < len(expr) {
		_, size = utf8.DecodeRuneInString(expr[end:])
		end += size
	}
	return end
}

// re2ClassEscape reads the escape inside a class whose backslash is at byte k of expr as regexp2 does in RE2 mode, returning the
// rune it stands for and the offset after it, and false where regexp2 would report an error.
func re2ClassEscape(expr string, k int) (rune, int, bool) {
	e, size := utf8.DecodeRuneInString(expr[k+1:])
	j := k + 1 + size
	hex := func(from, to int) (rune, bool) {
		if to > len(expr) || from == to {
			return 0, false
		}
		v, err := strconv.ParseUint(expr[from:to], 16, 32)
		if err != nil || v > unicode.MaxRune {
			return 0, false
		}
		return rune(v), true
	}
	switch {
	case e >= '0' && e <= '7':
		v, end := e-'0', j
		for end < len(expr) && end < k+4 && expr[end] >= '0' && expr[end] <= '7' {
			v = v*8 + rune(expr[end]-'0')
			end++
		}
		return v & 0xFF, end, true
	case e == 'x' && j < len(expr) && expr[j] == '{':
		brace := strings.IndexByte(expr[j:], '}')
		if brace < 0 {
			return 0, 0, false
		}
		r, ok := hex(j+1, j+brace)
		return r, j + brace + 1, ok
	case e == 'x':
		r, ok := hex(j, j+2)
		return r, j + 2, ok
	case e == 'u':
		r, ok := hex(j, j+4)
		return r, j + 4, ok
	case e == 'c':
		if j >= len(expr) {
			return 0, 0, false
		}
		r, size := utf8.DecodeRuneInString(expr[j:])
		if r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		return r - '@', j + size, r >= '@' && r < '@'+' '
	case e == 'a':
		return 0x07, j, true
	case e == 'b':
		return '\b', j, true
	case e == 'e':
		return 0x1B, j, true
	case e == 'f':
		return '\f', j, true
	case e == 'n':
		return '\n', j, true
	case e == 'r':
		return '\r', j, true
	case e == 't':
		return '\t', j, true
	case e == 'v':
		return '\v', j, true
	}
	return e, j, true
}

// re2GroupHead parses the group opening whose '(' is at byte i of expr the way regexp2 does in RE2 mode. It returns the offset after
// the head, the option scope after it, whether it opens a group (an inline option change and a backreference do not), and false where
// regexp2 would report an error.
func re2GroupHead(expr string, i int, scope re2Scope) (int, re2Scope, bool, bool) {
	j := i + 1
	if !strings.HasPrefix(expr[j:], "?") || strings.HasPrefix(expr[j:], "?)") {
		return j, scope, true, true
	}
	j++
	// past returns the offset just past the first c at or after from.
	past := func(from int, c byte) (int, re2Scope, bool, bool) {
		if end := strings.IndexByte(expr[from:], c); end >= 0 {
			return from + end + 1, scope, true, true
		}
		return len(expr), scope, true, false
	}
	switch {
	case j >= len(expr):
		return j, scope, true, false
	case strings.IndexByte(":=!>", expr[j]) >= 0:
		return j + 1, scope, true, true
	case expr[j] == '(':
		// A conditional: regexp2 scans its condition as the group that follows.
		return j, scope, true, true
	case strings.HasPrefix(expr[j:], "<=") || strings.HasPrefix(expr[j:], "<!"):
		return j + 2, scope, true, true
	case expr[j] == '<' || strings.HasPrefix(expr[j:], "P<"):
		return past(j, '>')
	case expr[j] == '\'':
		return past(j+1, '\'')
	case strings.HasPrefix(expr[j:], "P="):
		end, _, _, ok := past(j, ')')
		return end, scope, false, ok
	}
	inner, off := scope, false
	for ; j < len(expr); j++ {
		switch expr[j] {
		case '-':
			off = true
		case '+':
			off = false
		case 'i', 'I':
			inner.fold = !off
		case 'x', 'X':
			inner.spaced = !off
		case 'm', 'M', 'n', 'N', 's', 'S', 'u', 'U':
		case ')':
			return j + 1, inner, false, true
		case ':':
			return j + 1, inner, true, true
		default:
			return j, scope, true, false
		}
	}
	return j, scope, true, false
}

// re2PropertyEnd returns the offset just past a \p or \P property whose name starts at byte j of expr: one letter or a braced name.
func re2PropertyEnd(expr string, j int) (int, bool) {
	if j >= len(expr) {
		return 0, false
	}
	if expr[j] != '{' {
		_, size := utf8.DecodeRuneInString(expr[j:])
		return j + size, true
	}
	end := strings.IndexByte(expr[j:], '}')
	if end < 0 {
		return 0, false
	}
	return j + end + 1, true
}

// re2WordRune reports whether regexp2 reads r as part of a POSIX class name.
func re2WordRune(r rune) bool {
	return unicode.In(r, unicode.L, unicode.Mn, unicode.Nd, unicode.Pc) || r == '‍' || r == '‌'
}

// re2Shorthand returns the narrow set the RE2 shorthand letter stands for: \s and \S the RE2 spaces, \w and \W the ASCII word
// runes, \d and \D the ASCII digits. The uppercase letter adds the ranges the set leaves out.
func re2Shorthand(letter byte) [][2]rune {
	switch letter {
	case 's', 'S':
		return [][2]rune{{'\t', '\n'}, {'\f', '\r'}, {' ', ' '}}
	case 'w', 'W':
		return [][2]rune{{'0', '9'}, {'A', 'Z'}, {'_', '_'}, {'a', 'z'}}
	}
	return [][2]rune{{'0', '9'}}
}

// re2Posix returns the set a POSIX class name stands for in RE2 mode, nil for digit, which is the Unicode category Nd, and false for
// a name regexp2 refuses.
func re2Posix(name string) ([][2]rune, bool) {
	switch name {
	case "alnum":
		return [][2]rune{{'0', '9'}, {'A', 'Z'}, {'a', 'z'}}, true
	case "alpha":
		return [][2]rune{{'A', 'Z'}, {'a', 'z'}}, true
	case "ascii":
		return [][2]rune{{0, 0x7f}}, true
	case "blank":
		return [][2]rune{{'\t', '\t'}, {' ', ' '}}, true
	case "cntrl":
		return [][2]rune{{0, 0x1f}, {0x7f, 0x7f}}, true
	case "digit":
		return nil, true
	case "graph":
		return [][2]rune{{'!', '~'}}, true
	case "lower":
		return [][2]rune{{'a', 'z'}}, true
	case "print":
		return [][2]rune{{' ', '~'}}, true
	case "punct":
		return [][2]rune{{'!', '/'}, {':', '@'}, {'[', '`'}, {'{', '~'}}, true
	case "space":
		// The ECMAScript space set regexp2 uses for [:space:].
		return [][2]rune{{'\t', '\r'}, {' ', ' '}, {0xa0, 0xa0}, {0x1680, 0x1680}, {0x2000, 0x200a}, {0x2028, 0x2029}, {0x202f, 0x202f},
			{0x205f, 0x205f}, {0x3000, 0x3000}, {0xfeff, 0xfeff}}, true
	case "upper":
		return [][2]rune{{'A', 'Z'}}, true
	case "word":
		return [][2]rune{{'0', '9'}, {'A', 'Z'}, {'_', '_'}, {'a', 'z'}}, true
	case "xdigit":
		return [][2]rune{{'0', '9'}, {'A', 'F'}, {'a', 'f'}}, true
	}
	return nil, false
}

// re2Complement returns the ranges of the runes that ranges, which are in order and apart, leave out.
func re2Complement(ranges [][2]rune) [][2]rune {
	var out [][2]rune
	next := rune(0)
	for _, r := range ranges {
		if r[0] > next {
			out = append(out, [2]rune{next, r[0] - 1})
		}
		next = r[1] + 1
	}
	if next <= unicode.MaxRune {
		out = append(out, [2]rune{next, unicode.MaxRune})
	}
	return out
}

// re2Count returns how many runes ranges cover.
func re2Count(ranges [][2]rune) int {
	n := 0
	for _, r := range ranges {
		n += int(r[1]-r[0]) + 1
	}
	return n
}

// re2Write writes ranges as the members of a class.
func re2Write(ranges [][2]rune) string {
	var b strings.Builder
	for _, r := range ranges {
		fmt.Fprintf(&b, `\x{%x}`, r[0])
		if r[1] > r[0] {
			fmt.Fprintf(&b, `-\x{%x}`, r[1])
		}
	}
	return b.String()
}

// re2Runes lists the runes of set in order.
func re2Runes(set [][2]rune) []rune {
	var out []rune
	for _, r := range set {
		for c := r[0]; c <= r[1]; c++ {
			out = append(out, c)
		}
	}
	return out
}

// re2Holds reports whether set holds r.
func re2Holds(set [][2]rune, r rune) bool {
	return slices.ContainsFunc(set, func(span [2]rune) bool { return span[0] <= r && r <= span[1] })
}

// re2List writes runes, which are in order, as the members of a class, joining runs of consecutive runes into ranges.
func re2List(runes []rune) string {
	var b strings.Builder
	for i := 0; i < len(runes); {
		j := i
		for j+1 < len(runes) && runes[j+1] == runes[j]+1 {
			j++
		}
		fmt.Fprintf(&b, `\x{%x}`, runes[i])
		if j > i {
			fmt.Fprintf(&b, `-\x{%x}`, runes[j])
		}
		i = j + 1
	}
	return b.String()
}
