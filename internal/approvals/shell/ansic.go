package shell

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Where an ANSI-C rewrite stands: outside quotes, inside double quotes, inside a $( opened inside double quotes with its own paren depth,
// or inside a backtick opened inside double quotes
type ansiFrame struct {
	kind   byte
	parens int
}

// Characters a named escape of $'...' stands for
var ansiNamed = map[byte]rune{'a': '\a', 'b': '\b', 'e': '\x1b', 'E': '\x1b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '\\': '\\',
	'\'': '\'', '"': '"', '?': '?'}

// Text with every $'...' span the shell recognizes written as the single-quoted literal bash and zsh make of it, and the $ of each $"..."
// dropped, as that is a double-quoted string. Only escapes are decoded, nothing runs. $' is ANSI-C quoting outside quotes, also inside a
// $(...) or backtick substitution nested in double quotes; inside double quotes it is a literal $'. An unclosed $' stays as written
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

// One step of the rewrite from i, the offset after it
func ansiStep(text string, i int, stack *[]ansiFrame, b *strings.Builder) int {
	c, top := text[i], &(*stack)[len(*stack)-1]
	// A line continuation is removed before the shell splits words, inside double quotes too, so it can sit between a $ and the quote
	// that makes it $'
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
	// Offset of the character the shell sees right after a $
	after := i + 1
	if c == '$' {
		after = afterContinuations(text, after)
	}
	var following byte
	if after < len(text) {
		following = text[after]
	}
	// $$ is the PID: a quote or paren after it starts a word of its own, never $' or $"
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

// Offset after any run of backslash-newline pairs at i
func afterContinuations(text string, i int) int {
	for strings.HasPrefix(text[i:], "\\\n") {
		i += 2
	}
	return i
}

// Offset just past the quote that closes a $'...' body starting at body, -1 when none does. A backslash escapes any one character there,
// a newline or a quote included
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

// The single-quoted literal of a $'...' body: every escape decoded, the text cut at the first NUL as bash ends the string there, and each
// ' spelled '"'"' rather than '\”, since detection's normalization strips backslashes and would leave a quote unbalanced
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

// Decodes the escape at body[i], a backslash with a character after it, onto out, and the offset after it. The forms are tried in the
// order bash reads them: \x with one or two hex digits, one to three octal digits, \u with one to four hex digits, \U with one to eight,
// \c with any character, then a named escape. A hex or Unicode value that is a surrogate or past U+10FFFF stays as written, as bash
// writes those as raw bytes and never as a character; an escape bash does not name stays as written too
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

// Appends the character the digits of body[i+2:end] give in base, or the escape body[i:end] as written when that is no character
func ansiCode(out []byte, body string, i, end, base int) []byte {
	value, _ := strconv.ParseUint(body[i+2:end], base, 32)
	if value <= utf8.MaxRune && (value < 0xd800 || value > 0xdfff) {
		return utf8.AppendRune(out, rune(value))
	}
	return append(out, body[i:end]...)
}

// How many digits of base, at most limit, text starts with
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
