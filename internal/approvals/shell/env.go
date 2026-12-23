package shell

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// envEscapes maps GNU env -S escape sequences to characters; \_ and \c are handled separately.
var envEscapes = map[rune]string{'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v", '#': "#", '$': "$", '"': "\"", '\'': "'", '\\': "\\"}

// Maximum recursive env -S passes when a split string starts with another option (e.g., env -S '-S reboot').
const maxEnvSplits = 8

// SplitEnv splits a GNU env -S string using env's quoting and escape rules.
// Returns false on syntax errors or unresolved $ expansions.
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

// SplitEnvUnresolved splits an env -S string containing ${NAME} expansions without evaluating them.
// Leading NAME=value assignments and empty unquoted expansions are skipped to find the executable, while quoted words are retained.
func (l Lexer) SplitEnvUnresolved(payload string) ([]string, bool) {
	l.spend(utf8.RuneCountInString(payload))
	var out strings.Builder
	var names []string
	var quote byte
	// True when no characters have been added to the current word yet.
	fresh := true
	for i := 0; i < len(payload); {
		c := payload[i]
		if quote == 0 && (c == '#' && fresh || strings.HasPrefix(payload[i:], `\c`)) {
			// env ignores trailing text after a comment word or \c, so a $ there is allowed.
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
				// Marker survives quote removal so empty quoted words are preserved.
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
			out.WriteString("\x00")
			out.WriteString(strconv.Itoa(len(names)))
			out.WriteString("\x00")
			names = append(names, payload[i:end])
			i = end
			continue
		}
		_, size := utf8.DecodeRuneInString(payload[i:])
		out.WriteString(payload[i : i+size])
		i += size
	}
	marked := out.String()
	// Charges the budget for both the literal split and marker passes.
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

// expansionEnd returns the offset past a ${NAME} expansion at i, or -1 if invalid.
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

// envNameStart reports whether c can start an environment variable name.
func envNameStart(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// executableField returns the index of the command word after skipping leading assignments and unquoted expansions.
// Assignments are omitted because re-quoting them (e.g., 'A=${X}') would look like a command name.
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

// envMarker marks a quote (\x00Q\x00) or ${NAME} expansion (\x00N\x00) in a split field.
type envMarker struct {
	start, end int
	// Expansion index (-1 for quote markers, or capped at the expansion count).
	index int
}

// envMarkers extracts non-overlapping markers matching \x00(\d+|Q)\x00 from left to right.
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

// expandMarkers replaces marker tokens in field with their corresponding variable expressions.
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

// decimalDigit returns the numeric value of a Unicode decimal digit, or -1 if non-digit or unsupported by CPython.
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

// EnvSplit reconstructs the command line executed by env -S or --split-string using shell-safe quoting.
// If unresolved is true, ${NAME} expansions are preserved, and if nested options exceed maxEnvSplits, the remainder is appended to capped.
func (l Lexer) EnvSplit(tokens []string, unresolved bool, capped *[]string) (string, bool) {
	return l.envSplit(tokens, 0, unresolved, capped)
}

func (l Lexer) envSplit(tokens []string, depth int, unresolved bool, capped *[]string) (string, bool) {
	out, ok, _ := l.envSplitting(tokens, depth, unresolved, capped)
	return out, ok
}

// envSplitting is envSplit that also reports whether the split strings ran past maxEnvSplits.
func (l Lexer) envSplitting(tokens []string, depth int, unresolved bool, capped *[]string) (string, bool, bool) {
	for i := 1; i < len(tokens); {
		token := tokens[i]
		if token == "--" || !strings.HasPrefix(token, "-") {
			return "", false, false
		}
		var attached string
		var has bool
		if strings.HasPrefix(token, "--") {
			// env long options can be abbreviated (--split matches --split-string). Unknown options are treated as flags so a trailing -S remains visible.
			raw, value, equals := strings.Cut(token[2:], "=")
			full, kind, known := envOptions.longOption(raw)
			if !known || full != "split-string" {
				if known && kind == required && !equals {
					i += 2
				} else {
					i++
				}
				continue
			}
			attached, has = value, equals
		} else {
			// The first option taking a value in a short option cluster consumes the rest of the word or else the next word.
			owner, rest := byte(0), ""
			for k := 1; k < len(token); k++ {
				if envOptions.takes(token[k]) == required {
					owner, rest = token[k], token[k+1:]
					break
				}
			}
			if owner != 'S' {
				if owner != 0 && rest == "" {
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
			// Retains separators as literal data while preserving the resolved command word.
			args, ok = l.SplitEnvUnresolved(payload)
		}
		if !ok {
			return "", false, false
		}
		rebuilt := append(args, tokens[min(i+1, len(tokens)):]...)
		// env restarts its option scan over a split string that starts with a dash, so the string is more env options: one holding
		// another -S is split again, and otherwise the command is env reading those options, which the wrapper table reads in turn.
		// Splits nested past maxEnvSplits are not followed: the scan is marked incomplete and the rest is recorded in capped.
		leading := len(rebuilt) > 0 && strings.HasPrefix(rebuilt[0], "-")
		switch {
		case leading && depth < maxEnvSplits:
			nested, ok, cut := l.envSplitting(append([]string{"env"}, rebuilt...), depth+1, unresolved, capped)
			switch {
			case ok:
				return nested, true, cut
			case cut:
				return Join(rebuilt...), true, true
			}
			return Join(append([]string{"env"}, rebuilt...)...), true, false
		case leading:
			l.Unread("env -S strings nested deeper than the analyzer allows")
			if capped != nil {
				*capped = append(*capped, Join(rebuilt...))
				return "", false, true
			}
			return Join(rebuilt...), true, true
		}
		return Join(rebuilt...), true, false
	}
	return "", false, false
}
