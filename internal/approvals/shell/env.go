package shell

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// GNU env -S escapes and the characters they stand for. \_ and \c are read apart: \_ ends a word outside quotes and is a space inside them,
// and \c ends the string
var envEscapes = map[rune]string{'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v", '#': "#", '$': "$", '"': "\"", '\'': "'", '\\': "\\"}

// Times a split string that starts with an option is read again as env's own options (env -S '-S reboot')
const maxEnvSplits = 8

// Words GNU env -S makes of its string: env's own quotes and escapes, not a shell's. false when env would refuse the string or needs an
// expansion to know it, as ${NAME} is never evaluated: the environment the command runs in need not be this process's
func SplitEnv(payload string) ([]string, bool) {
	args := []string{}
	var word strings.Builder
	var quote rune
	started := false
	for i := 0; i < len(payload); {
		char, size := utf8.DecodeRuneInString(payload[i:])
		raw := payload[i : i+size]
		i += size
		if char == '\\' {
			if i == len(payload) {
				return nil, false
			}
			escaped, next := utf8.DecodeRuneInString(payload[i:])
			if quote == '\'' && escaped != '\'' && escaped != '\\' {
				word.WriteByte('\\')
				started = true
				continue
			}
			i += next
			if escaped == 'c' {
				if quote != 0 {
					return nil, false
				}
				break
			}
			if escaped == '_' && quote == 0 {
				if started {
					args = append(args, word.String())
				}
				word.Reset()
				started = false
				continue
			}
			if escaped == '_' {
				word.WriteByte(' ')
			} else {
				replacement, ok := envEscapes[escaped]
				if !ok {
					return nil, false
				}
				word.WriteString(replacement)
			}
			started = true
			continue
		}
		if (char == '\'' || char == '"') && (quote == 0 || char == quote) {
			if quote == 0 {
				quote = char
			} else {
				quote = 0
			}
			started = true
			continue
		}
		if quote == 0 && strings.ContainsRune(" \t\n\r\v\f", char) {
			if started {
				args = append(args, word.String())
			}
			word.Reset()
			started = false
			continue
		}
		if quote == 0 && char == '#' && !started {
			break
		}
		if char == '$' && quote != '\'' {
			return nil, false
		}
		word.WriteString(raw)
		started = true
	}
	if quote != 0 {
		return nil, false
	}
	if started {
		args = append(args, word.String())
	}
	return args, true
}

// Words GNU env -S makes of a string holding ${NAME} expansions, read without their values: an expansion in an argument stays as written,
// and the executable is the word env runs when every expansion before it is empty. A word made only of unquoted expansions vanishes, as env
// drops an empty word, while a quote anywhere in it, even "", keeps it. false when env would refuse the string, a $ not opening ${NAME} or
// a quote that never closes. Its work is charged to the lexer's budget
func (l Lexer) SplitEnvUnresolved(payload string) ([]string, bool) {
	l.spend(utf8.RuneCountInString(payload))
	var out strings.Builder
	var names []string
	var quote byte
	// No character of the current word read yet
	fresh := true
	for i := 0; i < len(payload); {
		c := payload[i]
		if quote == 0 && (c == '#' && fresh || strings.HasPrefix(payload[i:], `\c`)) {
			// env ignores the rest after a comment word or \c, so a $ there is no error
			if c == '\\' {
				out.WriteString(`\c`)
			} else {
				out.WriteByte('#')
			}
			break
		}
		if c == '\\' {
			n := 1
			if i+1 < len(payload) {
				_, size := utf8.DecodeRuneInString(payload[i+1:])
				n += size
			}
			out.WriteString(payload[i : i+n])
			fresh = quote == 0 && strings.HasPrefix(payload[i:], `\_`)
			i += n
			continue
		}
		fresh = quote == 0 && strings.IndexByte(" \t\n\r\v\f", c) >= 0
		if (c == '\'' || c == '"') && (quote == 0 || quote == c) {
			if quote == 0 {
				// The marker outlives the quote's removal, so the word stays even when nothing else is in it
				out.WriteByte(c)
				out.WriteString("\x00Q\x00")
				quote = c
				i++
				continue
			}
			quote = 0
		} else if c == '$' && quote != '\'' {
			end := expansionEnd(payload, i)
			if end < 0 {
				return nil, false
			}
			out.WriteString("\x00" + strconv.Itoa(len(names)) + "\x00")
			names = append(names, payload[i:end])
			i = end
			continue
		}
		_, size := utf8.DecodeRuneInString(payload[i:])
		out.WriteString(payload[i : i+size])
		i += size
	}
	marked := out.String()
	// The literal split and the marker passes read the marked string once each
	l.spend(utf8.RuneCountInString(marked))
	args, ok := SplitEnv(marked)
	if !ok {
		return nil, false
	}
	first := executableField(args)
	words := make([]string, 0, len(args)-first)
	for _, arg := range args[first:] {
		words = append(words, expandMarkers(arg, names))
	}
	return words, true
}

// Offset just past the ${NAME} expansion at i, -1 when the text there is not one
func expansionEnd(text string, i int) int {
	if !strings.HasPrefix(text[i:], "${") || i+2 >= len(text) || !envNameStart(text[i+2]) {
		return -1
	}
	for j := i + 3; j < len(text); j++ {
		switch c := text[j]; {
		case c == '}':
			return j + 1
		case !envNameStart(c) && (c < '0' || c > '9'):
			return -1
		}
	}
	return -1
}

// Whether c may start a variable name: an ASCII letter or an underscore
func envNameStart(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// Index of the word env runs among the marked words: past leading NAME=value words, which env sets and reads on from, so A=${X} ${Y} sudo
// runs sudo, and past words made only of unquoted expansions, which vanish. The assignments are left out of the projection because, quoted
// again as 'A=${X}', a shell walker would read one as the command. The word found loses its markers in place
func executableField(args []string) int {
	first := 0
	for first < len(args) {
		field := args[first]
		if Assigns(field) {
			first++
			continue
		}
		found := envMarkers(field, 0)
		if len(found) == 0 {
			break
		}
		if literal := expandMarkers(field, nil); literal != "" {
			args[first] = literal
			break
		}
		if slices.ContainsFunc(found, func(m envMarker) bool { return m.index < 0 }) {
			break
		}
		first++
	}
	return first
}

// A marker the unresolved split writes into its string: \x00Q\x00 where a quote opens, \x00N\x00 for the Nth ${NAME} expansion
type envMarker struct {
	start, end int
	// The expansion it stands for, -1 for a quote, the limit given for a number past it
	index int
}

// Markers of a marked word, left to right and apart, read as Python reads \x00(\d+|Q)\x00 with Unicode digits. A NUL, digits and a NUL
// written in the string itself read as a marker too, and its number past every expansion stands for nothing
func envMarkers(field string, limit int) []envMarker {
	var out []envMarker
	for i := 0; i < len(field); {
		k := strings.IndexByte(field[i:], 0)
		if k < 0 {
			break
		}
		at := i + k
		if strings.HasPrefix(field[at+1:], "Q\x00") {
			out = append(out, envMarker{at, at + 3, -1})
			i = at + 3
			continue
		}
		j, index := at+1, 0
		for j < len(field) {
			r, size := utf8.DecodeRuneInString(field[j:])
			digit := decimalDigit(r)
			if digit < 0 {
				break
			}
			if index <= limit {
				index = index*10 + digit
			}
			j += size
		}
		if j > at+1 && j < len(field) && field[j] == 0 {
			out = append(out, envMarker{at, j + 1, min(index, limit)})
			i = j + 1
			continue
		}
		i = at + 1
	}
	return out
}

// Marked word with each marker replaced by the expansion it stands for. A quote's marker and a number past the last expansion stand for
// nothing
func expandMarkers(field string, names []string) string {
	found := envMarkers(field, len(names))
	if len(found) == 0 {
		return field
	}
	var b strings.Builder
	previous := 0
	for _, m := range found {
		b.WriteString(field[previous:m.start])
		if m.index >= 0 && m.index < len(names) {
			b.WriteString(names[m.index])
		}
		previous = m.end
	}
	b.WriteString(field[previous:])
	return b.String()
}

// Value of a decimal digit of any script as Python's \d and int read one, -1 for any other character. Unicode puts each script's ten
// decimal digits on consecutive code points from zero to nine, so a digit's value is its offset in its run of ten. strs.Digit keeps out
// the digits CPython does not know
func decimalDigit(r rune) int {
	if r >= '0' && r <= '9' {
		return int(r - '0')
	}
	if r < utf8.RuneSelf || !unicode.IsDigit(r) || !strs.Digit(r) {
		return -1
	}
	for _, span := range unicode.Nd.R16 {
		if lo := rune(span.Lo); r >= lo && r <= rune(span.Hi) {
			return int(r-lo) % 10
		}
	}
	for _, span := range unicode.Nd.R32 {
		if lo := rune(span.Lo); r >= lo && r <= rune(span.Hi) {
			return int(r-lo) % 10
		}
	}
	return -1
}

// Command line GNU env runs for the env -S or --split-string string among the tokens, whose first is env, joined as shlex.join quotes
// words so a separator inside one stays data: only a real shell -c carrier turns these bytes into code. false when env's own options end
// before a split string or the string can't be read. unresolved also reads a string holding ${NAME} expansions, which only the
// approvals.deny projection asks for. A split that still starts with an option after eight readings goes to capped when it is given and
// gives false, so the caller refuses rather than read an option as the command
func (l Lexer) EnvSplit(tokens []string, unresolved bool, capped *[]string) (string, bool) {
	return l.envSplit(tokens, 0, unresolved, capped)
}

func (l Lexer) envSplit(tokens []string, depth int, unresolved bool, capped *[]string) (string, bool) {
	for i := 1; i < len(tokens); {
		token := tokens[i]
		if token == "--" || !strings.HasPrefix(token, "-") {
			return "", false
		}
		option, value, equals := strings.Cut(token, "=")
		var attached string
		var has bool
		switch {
		case option == "--split-string":
			attached, has = value, equals
		case strings.HasPrefix(token, "--"):
			// env takes no abbreviated long option here: --s=... and --split are not the split string
			if !equals && walkValued["env"][option] {
				i += 2
			} else {
				i++
			}
			continue
		default:
			// A getopt bundle: the first option taking a value owns the rest of the word (-iS'nice', and -uS, where S is -u's value)
			_, owner, rest := ShortBundle("env", token)
			if owner != "-S" {
				if owner != "" && rest == "" {
					i += 2
				} else {
					i++
				}
				continue
			}
			attached, has = rest, rest != ""
		}
		payload := attached
		if !has {
			i++
			payload = ""
			if i < len(tokens) {
				payload = tokens[i]
			}
		}
		args, ok := SplitEnv(payload)
		if !ok && unresolved {
			// env still splits an argv: separators stay data, and the executable is the word left when its expansions are empty
			args, ok = l.SplitEnvUnresolved(payload)
		}
		if !ok {
			return "", false
		}
		rebuilt := append(args, tokens[min(i+1, len(tokens)):]...)
		// env reads a split string that starts with an option as more of its own options (env -S '-S reboot')
		leading := len(rebuilt) > 0 && strings.HasPrefix(rebuilt[0], "-")
		if leading && depth < maxEnvSplits {
			if nested, ok := l.envSplit(append([]string{"env"}, rebuilt...), depth+1, unresolved, capped); ok {
				return nested, true
			}
		} else if leading && capped != nil {
			*capped = append(*capped, Join(rebuilt...))
			return "", false
		}
		return Join(rebuilt...), true
	}
	return "", false
}
