package skills

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/pyast"
)

// sourceLines indexes joined source lines to map byte offsets to 0-based line and rune columns.
type sourceLines struct {
	src string
	// Byte offset where each line starts.
	starts []int
	// Cumulative rune counts per byte offset, nil when src is pure ASCII.
	runes []int32
}

func newSourceLines(lines []string) (sourceLines, string) {
	src := strings.Join(lines, "\n")
	s := sourceLines{src: src, starts: make([]int, len(lines))}
	offset := 0
	for i, line := range lines {
		s.starts[i] = offset
		offset += len(line) + 1
	}
	if !ascii(src) {
		s.runes = make([]int32, len(src)+1)
		count := int32(0)
		for at := range src {
			s.runes[at] = count
			count++
		}
		s.runes[len(src)] = count
	}
	return s, src
}

// ascii reports whether text contains only 7-bit ASCII bytes.
func ascii(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// at returns the 0-based line and rune column for byte offset within s.
func (s sourceLines) at(offset int) (int, int) {
	if len(s.starts) == 0 {
		return 0, 0
	}
	offset = max(0, min(offset, len(s.src)))
	row := max(0, sort.Search(len(s.starts), func(i int) bool { return s.starts[i] > offset })-1)
	if s.runes == nil {
		return row, offset - s.starts[row]
	}
	return row, int(s.runes[offset] - s.runes[s.starts[row]])
}

// codeViews tokenizes Python lines once, blanking comments and string-interior parentheses in the view output
// while flagging comment and literal text positions in inText (excluding f/t-string expressions).
// Returns ok=false if tokenization fails so callers can fall back to raw lines.
func codeViews(lines []string) (view []string, inText [][]bool, ok bool) {
	pos, src := newSourceLines(lines)
	tokens, err := pyast.Tokenize(src)
	if err != nil {
		return nil, nil, false
	}
	rows := make([][]rune, len(lines))
	inText = make([][]bool, len(lines))
	for i, line := range lines {
		rows[i] = []rune(line)
		inText[i] = make([]bool, len(rows[i]))
	}
	for _, t := range tokens {
		if t.Kind != pyast.Comment && t.Kind != pyast.String && t.Kind != pyast.FStringMiddle && t.Kind != pyast.TStringMiddle {
			continue
		}
		r0, c0 := pos.at(t.Start)
		r1, c1 := pos.at(t.End)
		for r := r0; r <= r1 && r < len(rows); r++ {
			row := rows[r]
			b := len(row)
			if r == r1 {
				b = min(c1, b)
			}
			a := 0
			if r == r0 {
				a = min(c0, b)
			}
			for c := a; c < b; c++ {
				inText[r][c] = true
				if t.Kind == pyast.Comment || row[c] == '(' || row[c] == ')' {
					row[c] = ' '
				}
			}
		}
	}
	view = make([]string, len(rows))
	for i, row := range rows {
		view[i] = string(row)
	}
	return view, inText, true
}

// tripleOpen matches a Python triple-quoted string opener with an optional prefix.
var tripleOpen = regexp.MustCompile(`^[A-Za-z]{0,2}(?:"""|''')`)

// docstringLines returns 1-based line numbers belonging to Python triple-quoted string literals
// (excluding f-string expression lines). Returns an empty map if the source fails to tokenize.
func docstringLines(lines []string) map[int]bool {
	src := strings.Join(lines, "\n")
	doc := map[int]bool{}
	tokens, err := pyast.Tokenize(src)
	if err != nil {
		return doc
	}
	// Lines containing an f-string replacement expression are code rather than prose.
	expr := map[int]bool{}
	// Stack of active f-strings tracking whether each uses triple quotes.
	var fstrings []bool
	for _, t := range tokens {
		text := src[max(0, min(t.Start, len(src))):max(0, min(t.End, len(src)))]
		switch t.Kind {
		case pyast.FStringStart:
			fstrings = append(fstrings, tripleOpen.MatchString(text))
		case pyast.FStringEnd:
			if len(fstrings) > 0 {
				fstrings = fstrings[:len(fstrings)-1]
			}
		}
		boundary := t.Kind == pyast.FStringStart || t.Kind == pyast.FStringEnd
		switch {
		case (t.Kind == pyast.String || boundary) && tripleOpen.MatchString(text),
			t.Kind == pyast.FStringMiddle && len(fstrings) > 0 && fstrings[len(fstrings)-1]:
			for r := t.Row; r <= t.EndRow; r++ {
				doc[r] = true
			}
		case len(fstrings) > 0 && !boundary && t.Kind != pyast.FStringMiddle:
			for r := t.Row; r <= t.EndRow; r++ {
				expr[r] = true
			}
		}
	}
	for r := range expr {
		delete(doc, r)
	}
	return doc
}
