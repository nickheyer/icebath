package shell

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// ansiFrame tracks the parser context for ANSI-C quote expansion: unquoted ('u'), double-quoted ('"'), $(...) ('('), or backtick ('`').
type ansiFrame struct {
	kind   byte
	parens int
}

// ansiNamed maps ANSI-C escape characters to their decoded runes.
var ansiNamed = map[byte]rune{'a': '\a', 'b': '\b', 'e': '\x1b', 'E': '\x1b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '\\': '\\',
	'\'': '\'', '"': '"', '?': '?'}

// ExpandANSIC decodes $'...' ANSI-C strings into single-quoted literals and drops the leading $ from $"...".
// Inside double quotes, $' is literal unless nested in $(...) or backticks. Unclosed $' spans remain unchanged.
func ExpandANSIC(text string) string {
	if !strings.Contains(text, "$") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	stack := []ansiFrame{{kind: 'u'}}
	for i := 0; i < len(text); {
		i = ansiStep(text, i, &stack, &b)
	}
	return b.String()
}

// ansiStep advances one step from index i and returns the next offset.
func ansiStep(text string, i int, stack *[]ansiFrame, b *strings.Builder) int {
	c, top := text[i], &(*stack)[len(*stack)-1]
	// Line continuations are stripped before splitting, including between $ and ' in $'...'.
	if strings.HasPrefix(text[i:], "\\\n") {
		return i + 2
	}
	if c == '\\' {
		end := i + 1
		if end < len(text) {
			_, size := runeAt(text, end)
			end += size
		}
		b.WriteString(text[i:end])
		return end
	}
	// Next non-continuation byte after $.
	after := i + 1
	if c == '$' {
		after = afterContinuations(text, after)
	}
	var following byte
	if after < len(text) {
		following = text[after]
	}
	// $$ expands to the PID, so a trailing quote or paren does not start $' or $".
	if c == '$' && following == '$' {
		b.WriteString("$$")
		return after + 1
	}
	if top.kind == '"' {
		switch {
		case c == '"':
			*stack = (*stack)[:len(*stack)-1]
		case c == '$' && following == '(':
			*stack = append(*stack, ansiFrame{kind: '('})
			b.WriteString("$(")
			return after + 1
		case c == '`':
			*stack = append(*stack, ansiFrame{kind: '`'})
			b.WriteByte('`')
			return i + 1
		}
		b.WriteByte(c)
		return i + 1
	}
	if c == '$' && following == '\'' {
		if end := ansiSpanEnd(text, after+1); end >= 0 {
			b.WriteString(ansiLiteral(text[after+1 : end-1]))
			return end
		}
	}
	if c == '$' && following == '"' {
		return after
	}
	if c == '\'' {
		end := len(text)
		if k := strings.IndexByte(text[i+1:], '\''); k >= 0 {
			end = i + 1 + k + 1
		}
		b.WriteString(text[i:end])
		return end
	}
	if c == '#' && CommentAt(text, i) {
		end := len(text)
		if k := strings.IndexByte(text[i:], '\n'); k >= 0 {
			end = i + k
		}
		b.WriteString(text[i:end])
		return end
	}
	switch {
	case c == '"':
		*stack = append(*stack, ansiFrame{kind: '"'})
	case top.kind == '`' && c == '`':
		*stack = (*stack)[:len(*stack)-1]
	case top.kind == '(' && c == '(':
		top.parens++
	case top.kind == '(' && c == ')':
		if top.parens > 0 {
			top.parens--
		} else {
			*stack = (*stack)[:len(*stack)-1]
		}
	}
	b.WriteByte(c)
	return i + 1
}

// afterContinuations returns the offset after any backslash-newline continuations starting at i.
func afterContinuations(text string, i int) int {
	for strings.HasPrefix(text[i:], "\\\n") {
		i += 2
	}
	return i
}

// ansiSpanEnd returns the offset past the closing single quote of a $'...' body, or -1 if unclosed.
func ansiSpanEnd(text string, body int) int {
	for i := body; i < len(text); {
		switch text[i] {
		case '\\':
			if i+1 >= len(text) {
				return -1
			}
			_, size := runeAt(text, i+1)
			i += 1 + size
		case '\'':
			return i + 1
		default:
			_, size := runeAt(text, i)
			i += size
		}
	}
	return -1
}

// ansiLiteral decodes escapes in a $'...' body, truncates at NUL, and escapes embedded single quotes as '"'"'.
// Backslash-escaping quotes would break after detection normalization strips backslashes.
func ansiLiteral(body string) string {
	decoded := make([]byte, 0, len(body))
	for i := 0; i < len(body); {
		if body[i] != '\\' || i+1 >= len(body) {
			decoded = append(decoded, body[i])
			i++
			continue
		}
		var end int
		decoded, end = ansiEscape(decoded, body, i)
		i = end
	}
	literal, _, _ := strings.Cut(string(decoded), "\x00")
	return "'" + strings.ReplaceAll(literal, "'", `'"'"'`) + "'"
}

// ansiEscape decodes a backslash escape at body[i] in bash priority order (\x, octal, \u, \U, \c, named).
// Surrogates, out-of-range code points, and unrecognized escapes are preserved verbatim.
func ansiEscape(out []byte, body string, i int) ([]byte, int) {
	c := body[i+1]
	switch {
	case c == 'x':
		if n := ansiDigits(body[i+2:], 2, 16); n > 0 {
			return ansiCode(out, body, i, i+2+n, 16), i + 2 + n
		}
	case c >= '0' && c <= '7':
		n := ansiDigits(body[i+1:], 3, 8)
		value, _ := strconv.ParseUint(body[i+1:i+1+n], 8, 32)
		return utf8.AppendRune(out, rune(value&0xff)), i + 1 + n
	case c == 'u':
		if n := ansiDigits(body[i+2:], 4, 16); n > 0 {
			return ansiCode(out, body, i, i+2+n, 16), i + 2 + n
		}
	case c == 'U':
		if n := ansiDigits(body[i+2:], 8, 16); n > 0 {
			return ansiCode(out, body, i, i+2+n, 16), i + 2 + n
		}
	case c == 'c':
		if i+2 < len(body) {
			r, size := runeAt(body, i+2)
			return utf8.AppendRune(out, r&0x1f), i + 2 + size
		}
	}
	_, size := runeAt(body, i+1)
	if named, ok := ansiNamed[c]; ok && size == 1 {
		return utf8.AppendRune(out, named), i + 2
	}
	return append(out, body[i:i+1+size]...), i + 1 + size
}

// ansiCode appends the decoded Unicode rune for body[i+2:end] in base, or the raw slice if out of range or a surrogate.
func ansiCode(out []byte, body string, i, end, base int) []byte {
	value, _ := strconv.ParseUint(body[i+2:end], base, 32)
	if value <= utf8.MaxRune && (value < 0xd800 || value > 0xdfff) {
		return utf8.AppendRune(out, rune(value))
	}
	return append(out, body[i:end]...)
}

// ansiDigits counts up to limit leading digits in the given base.
func ansiDigits(text string, limit, base int) int {
	n := 0
	for n < limit && n < len(text) {
		c := text[n]
		switch {
		case c >= '0' && c <= '7':
		case base == 16 && (c >= '8' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'):
		default:
			return n
		}
		n++
	}
	return n
}
