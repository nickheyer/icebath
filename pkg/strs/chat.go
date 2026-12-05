package strs

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A word of a line as a user types it in a session, and where it lies in the line with its quotes
type Word struct {
	Text       string
	Start, End int
}

// Words of a line as a user types them in a session: split at spaces and line breaks, a run in single or double quotes kept whole. A
// backslash keeps the quote, backslash or space after it as it is and joins a line to the next before a line break, and is itself before
// anything else, as in a path of Windows. Inside double quotes it keeps a quote, a backslash, a $ or a backquote. A quote right after a
// letter or a digit of a word is the word's own, as in don't or Nick's, and so is a single quote between two letters inside single quotes,
// so a name such as Nick's site reads as typed and words Quote wrote read back as they were. An error a user reads for a quote never
// closed or a backslash ending the line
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
		return nil, fmt.Errorf("The quote %c before %s is never closed. Close it, or put a backslash before a quote that is part of the "+
			"words.", quote, strconv.Quote(Typed(line[opened+1:])))
	case esc:
		return nil, errors.New("The line ends with a backslash. Remove it, or write two backslashes for a literal backslash.")
	case in:
		out = append(out, Word{Text: word.String(), Start: start, End: len(line)})
	}
	return out, nil
}

// Typed returns a word as typed, whole and on one line, for an answer that names what it could not take.
func Typed(word string) string {
	return Line(word)
}
