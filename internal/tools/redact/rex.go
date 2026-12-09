package redact

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
)

// The helpers below run regexp2 patterns the way Python's re module runs them: every match left to right, a group by name with its byte
// span, a fullmatch, and a substitution that splices the text by byte spans. A regexp2 search errs only when it runs past the MatchTimeout
// of its pattern, which no pattern of this package sets, so an error reads as no match.

// Each match of the pattern in the text, left to right and never overlapping, as finditer gives them, until yield returns false
func each(re *regexp2.Regexp, text string, yield func(m *regexp2.Match) bool) {
	for m, _ := re.FindStringMatch(text); m != nil; m, _ = re.FindNextMatch(m) {
		if !yield(m) {
			return
		}
	}
}

// Text with each match of the pattern replaced by what fn makes of it, as re.sub with a function does. A match fn gives back as it found
// it keeps its bytes as they were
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

// A pattern that full matches against the whole of a text: the pattern as written, for searches, and its twin anchored at both ends,
// compiled from the same text with the same options, its case folding, its RE2 syntax and the rest. Only a pattern declared this way can
// be given to full
type whole struct {
	re, twin *regexp2.Regexp
}

// The pattern compiled for searches and for full matches, with the options given. It panics on a pattern that does not compile, as
// regexp2.MustCompile does, so it is for the fixed patterns of the package
func wholeOf(expr string, options ...regexp2.CompileOption) *whole {
	w := &whole{re: regexp2.MustCompile(expr, options...)}
	twin, err := regexp2.Compile(`\A(?:`+expr+`)\z`, options...)
	if err != nil {
		// A pattern whose last words are a comment of its free spacing mode: the line break ends the comment before the anchor
		twin = regexp2.MustCompile(`\A(?:`+expr+"\n)\\z", options...)
	}
	w.twin = twin
	return w
}

// Whether the pattern matches the whole of s, as re.fullmatch does: every way the pattern can match is tried against both ends, not only
// the first match a search gives
func full(w *whole, s string) bool {
	matched, _ := w.twin.MatchString(s)
	return matched
}

// Text of a group of the match, named or numbered, and its byte span in the text, or "", -1, -1 when the group took no part in the match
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

// Pattern text that a case folding compile, regexp2's IgnoreCase or the (?i) of Go's regexp, folds as Python's re.IGNORECASE folds it.
// Python also takes the dotless and the dotted i (U+0131, U+0130) for an i, which the simple folding of both leaves apart, so each i or I
// the pattern matches where case folds, written alone, as an escape or in a class or range, takes both of them in. Escapes, group names,
// conditions and comments are copied as written, and a group whose flags turn folding off is left as it is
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
				// A hyphen that ends the class stands for itself, and the two letters written after it would make it a range up to them,
				// which takes the hyphen out of the class and a run of other characters in. They go in before it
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

// Byte after the first c at or after byte from, or the end of the text
func caseAfter(expr string, from int, c byte) int {
	if from >= len(expr) {
		return len(expr)
	}
	if k := strings.IndexByte(expr[from:], c); k >= 0 {
		return from + k + 1
	}
	return len(expr)
}

// Where the escape at byte i ends: \x{...}, \p{...}, \P{...} and \k<...> with all they hold, \xHH and \uHHHH with their digits, else the
// one character after the backslash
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

// The character written at byte k of a pattern or of the inside of a class and where it ends, -1 for an escape that stands for many
// characters or for none, such as \d, \p{L} or \b, and for a POSIX class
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

// Index of the ] that closes the class opening at byte i: a ] first, after a ^ or not, is a character of it, and escapes and POSIX
// classes are read whole. len(expr) when none closes it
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

// Whether the inside of a class holds an i or an I, as a character, an escape of one, or inside a range, a negated class too: Python
// folds the dotless and the dotted i in or out of it with the i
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

// Whether the inside of a class ends with a hyphen that stands for itself there: one written as itself, last, that does not end a range,
// as the second hyphen of +-- does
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

// Where the head of the group opening at byte i ends, whether case folds inside it, and whether it opens a group of its own: a comment
// opens none, and flags with no colon set the folding of the rest of the group around them. A group name or condition is part of the head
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
		// (?P=name) refers back to a group and opens none
		if j+1 < len(expr) && expr[j+1] == '=' {
			return caseAfter(expr, j, ')'), fold, false
		}
		return caseAfter(expr, j+1, '>'), fold, true
	case '\'':
		return caseAfter(expr, j+1, '\''), fold, true
	case '(':
		// A lookaround condition is a group of its own, read next; a named or numbered one is copied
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
		case c == 'i':
			next = on
		case c == ':':
			return j + 1, next, true
		case c == ')':
			return j + 1, next, false
		case c < 'a' || c > 'z':
			return j, fold, true
		}
	}
	return j, fold, true
}

// A text decoded to runes once, with the byte offset of each, for scans that resume at any rune: regexp2 decodes a string again for
// every search it starts, and a match found in runes knows only rune indices
type runes struct {
	text string
	r    []rune
	// Byte offset in text of each rune, and len(text) past the last
	at []int
}

// The text decoded, a byte that is not UTF-8 one rune of its own, as regexp2 reads it
func textRunes(text string) *runes {
	s := &runes{text: text, r: make([]rune, 0, len(text)), at: make([]int, 0, len(text)+1)}
	for i, c := range text {
		s.r = append(s.r, c)
		s.at = append(s.at, i)
	}
	s.at = append(s.at, len(text))
	return s
}

// The runes as a text of their own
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

// First match of the pattern that starts at or after rune from, nil for none. What comes before from is still seen by a lookbehind,
// as Python's search from a position sees it
func (s *runes) find(re *regexp2.Regexp, from int) *regexp2.Match {
	if from > len(s.r) {
		return nil
	}
	m, _ := re.FindRunesMatchStartingAt(s.r, from)
	return m
}

// Bytes of the text from rune i to rune j
func (s *runes) slice(i, j int) string {
	return s.text[s.at[i]:s.at[j]]
}

// Byte span in the text of a capture of a match found in these runes
func (s *runes) span(c *regexp2.Capture) (int, int) {
	return s.at[c.RuneIndex], s.at[c.RuneIndex+c.RuneLength]
}
