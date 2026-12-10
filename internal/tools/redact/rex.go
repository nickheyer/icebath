package redact

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
)

// Regexp2 helpers matching Python re semantics: left-to-right finditer, named/numbered group byte spans,
// fullmatch, and byte-span substitution. Unset MatchTimeout means regexp2 searches never time out.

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
