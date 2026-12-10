package strs

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Word represents a parsed token from a session input line, with its byte range including quotes.
type Word struct {
	Text       string
	Start, End int
}

// Chat splits a session input line on spaces and line breaks while preserving single- and double-quoted segments.
// Backslashes escape quotes, backslashes, and whitespace outside quotes (or $, backticks, ", and \ inside double quotes), join across newlines, and stay literal elsewhere.
func Chat(line string) ([]Word, error) {
	var out []Word
	var word strings.Builder
	in, esc := false, false
	quote, last := rune(0), rune(0)
	start, opened := 0, 0
	begin := func(at int) {
		if !in {
			in, start = true, at
		}
	}
	add := func(r rune) {
		word.WriteRune(r)
		last = r
	}
	lettered := func() bool { return unicode.IsLetter(last) || unicode.IsDigit(last) }
	for i := 0; i < len(line); {
		r, size := utf8.DecodeRuneInString(line[i:])
		next, _ := utf8.DecodeRuneInString(line[i+size:])
		switch {
		case esc:
			esc = false
			switch {
			case r == '\n':
			case quote == '"' && !strings.ContainsRune("$`\"\\", r):
				add('\\')
				add(r)
			default:
				add(r)
			}
		case quote == '\'':
			if r == '\'' && !(lettered() && unicode.IsLetter(next)) {
				quote = 0
			} else {
				add(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				esc = true
			default:
				add(r)
			}
		case r == '\\' && next == '\n':
			esc = true
		case r == '\\' && strings.ContainsRune("'\"\\ \t", next):
			begin(i)
			esc = true
		case r == '\\' && next == utf8.RuneError && i+size == len(line):
			return nil, errors.New("The line ends with a backslash. Remove it, or write two backslashes for a literal backslash.")
		case (r == '\'' || r == '"') && in && lettered():
			add(r)
		case r == '\'' || r == '"':
			begin(i)
			quote, opened = r, i
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if in {
				out = append(out, Word{Text: word.String(), Start: start, End: i})
				word.Reset()
				in, last = false, 0
			}
		default:
			begin(i)
			add(r)
		}
		i += size
	}
	switch {
	case quote != 0:
		return nil, fmt.Errorf("The quote %c before %s is unclosed. Close it, or put a backslash before a literal quote.",
			quote, strconv.Quote(Typed(line[opened+1:])))
	case esc:
		return nil, errors.New("The line ends with a backslash. Remove it, or write two backslashes for a literal backslash.")
	case in:
		out = append(out, Word{Text: word.String(), Start: start, End: len(line)})
	}
	return out, nil
}

// Typed formats a token on a single line for use in error messages.
func Typed(word string) string {
	return Line(word)
}
