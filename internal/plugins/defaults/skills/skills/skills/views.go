package skills

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/pyast"
)

// Where the lines of a joined source sit, to read a byte offset as a line and a column in characters
type sourceLines struct {
	src string
	// Byte offset where each line starts
	starts []int
	// Characters before each byte offset, nil when the source is ASCII and both counts agree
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

// Whether every byte of the text is ASCII
func ascii(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Line, from 0, and column in characters of a byte offset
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

// One tokenize pass over a .py file's lines. view is each line with its comments blanked and the parentheses inside its string text
// as spaces, so a call's arguments end at its real closing parenthesis; inText marks, by character, the columns of string and comment
// text. The replacement fields of an f-string or t-string stay code. ok is false when the file does not tokenize, and callers then
// read whole lines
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

// A token that opens a triple quoted string after a prefix of at most two letters
var tripleOpen = regexp.MustCompile(`^[A-Za-z]{0,2}(?:"""|''')`)

// Lines, from 1, inside or on the edge of triple quoted strings: a one line docstring, and the opening, inner and closing lines of a
// longer one, with the literal text of a triple quoted f-string but never a line holding one of its {...} fields, which is code.
// Read from Python tokens, so a lone triple quote or one inside another string marks nothing, and a file of any kind that does not
// tokenize marks no line at all. Only the rules tuned for docstring prose skip these lines
func docstringLines(lines []string) map[int]bool {
	src := strings.Join(lines, "\n")
	doc := map[int]bool{}
	tokens, err := pyast.Tokenize(src)
	if err != nil {
		return doc
	}
	// Lines holding a {...} field of an f-string: code, never prose
	expr := map[int]bool{}
	// Open f-strings, true where triple quoted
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
