package strs

import (
	"errors"
	"regexp"
	"strings"
	"sync"
)

// Shell splits a command line using POSIX shell quoting and backslash rules, joining lines on trailing backslashes.
// It returns a user-facing error if a quote or trailing backslash is unclosed.
func Shell(line string) ([]string, error) {
	var words []string
	var cur strings.Builder
	// in tracks whether a token is active, esc tracks a pending backslash, and begun tracks whether a token started before esc.
	in, esc, begun := false, false, false
	quote := rune(0)
	for _, r := range line {
		switch {
		case esc:
			esc = false
			switch {
			case r == '\n':
				in = begun
			case quote == '"' && !strings.ContainsRune("$`\"\\", r):
				cur.WriteRune('\\')
				cur.WriteRune(r)
			default:
				cur.WriteRune(r)
			}
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				esc, begun = true, true
			default:
				cur.WriteRune(r)
			}
		case r == '\\':
			esc, in, begun = true, true, in
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	switch {
	case quote != 0:
		return nil, errors.New("Unclosed " + string(quote) + " quote.")
	case esc:
		return nil, errors.New("The line ends with a backslash.")
	case in:
		words = append(words, cur.String())
	}
	return words, nil
}

// plainWord matches tokens a POSIX shell reads correctly without quotes, compiled on first use.
var plainWord = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[\w@%+=:,./-]+$`) })

// Quote formats tokens so a POSIX shell parses them back identically, single-quoting empty or special-character tokens.
func Quote(words ...string) string {
	out := make([]string, len(words))
	plain := plainWord()
	for i, word := range words {
		if plain.MatchString(word) {
			out[i] = word
			continue
		}
		out[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
}
