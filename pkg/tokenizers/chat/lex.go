package chat

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// How a template treats the whitespace around its tags, as Jinja's environment options say
type Options struct {
	// The first newline after a block or comment tag is removed
	TrimBlocks bool
	// Spaces and tabs from the start of a line to a block or comment tag are removed
	LStripBlocks bool
	// A newline ending the template is kept
	KeepTrailingNewline bool
}

// What transformers renders chat templates with: blocks trimmed and stripped
var HuggingFace = Options{TrimBlocks: true, LStripBlocks: true}

// One piece of a template's source: text, or a tag with what is between its delimiters
type chunk struct {
	kind  byte // 't' text, 'v' {{ }}, 'b' {% %}, 'c' {# #}
	body  string
	line  int
	left  byte // '-' or '+' just inside the opening delimiter
	right byte // '-' or '+' just inside the closing delimiter
	// The tag opens a raw block, whose text trim_blocks leaves whole, as Jinja's raw_begin takes no newline after it
	raw bool
}

// Whether Python reads the rune as whitespace, as str.isspace, str.strip and the \s of its regular expressions do: Go's White_Space
// and the separators U+001C to U+001F
func pySpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// The chunks of a template, whitespace control applied to the text between them as Jinja's lexer applies it. Before anything else the
// source's \r\n, \r and \n are read as \n, and one newline ending it is dropped unless it is to be kept
func scan(src string, opts Options) ([]chunk, error) {
	src = strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n")
	if !opts.KeepTrailingNewline {
		src = strings.TrimSuffix(src, "\n")
	}
	var out []chunk
	line := 1
	for len(src) > 0 {
		i := indexTag(src)
		if i < 0 {
			out = append(out, chunk{kind: 't', body: src, line: line})
			break
		}
		if i > 0 {
			out = append(out, chunk{kind: 't', body: src[:i], line: line})
			line += strings.Count(src[:i], "\n")
			src = src[i:]
		}
		open := src[:2]
		closer := map[string]string{"{{": "}}", "{%": "%}", "{#": "#}"}[open]
		kind := map[string]byte{"{{": 'v', "{%": 'b', "{#": 'c'}[open]
		rest := src[2:]
		c := chunk{kind: kind, line: line}
		if len(rest) > 0 && (rest[0] == '-' || rest[0] == '+') {
			c.left, rest = rest[0], rest[1:]
		}
		end := closingAt(rest, closer, kind)
		if end < 0 {
			return nil, fmt.Errorf("chat: line %d opens %s and never closes it", line, open)
		}
		body := rest[:end]
		// A block or comment tag ends with +, - or neither before its delimiter; a variable tag with - or neither, a + before its }}
		// being part of its expression
		if n := len(body); n > 0 && (body[n-1] == '-' || body[n-1] == '+' && kind != 'v') {
			c.right, body = body[n-1], body[:n-1]
		}
		c.body = body
		consumed := len(src) - len(rest) + end + len(closer)
		line += strings.Count(src[:consumed], "\n")
		src = src[consumed:]
		if kind == 'b' && strings.TrimFunc(body, pySpace) == "raw" {
			// Jinja's raw_begin ends with -%} or %} alone: {% raw +%} is a tag named raw, which it knows of none
			if c.right == '+' {
				return nil, fmt.Errorf("chat: line %d: a raw block can't open with +%%}, which Jinja reads as an unknown tag raw", line)
			}
			c.raw = true
			stop, after, inner, err := rawEnd(src)
			if err != nil {
				return nil, fmt.Errorf("chat: line %d: %w", line, err)
			}
			out = append(out, c, chunk{kind: 't', body: inner, line: line}, stop)
			line += strings.Count(src[:after], "\n")
			src = src[after:]
			continue
		}
		out = append(out, c)
	}
	trimWhitespace(out, opts)
	return out, nil
}

// Index of the next tag's opening delimiter
func indexTag(s string) int {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '{' && (s[i+1] == '{' || s[i+1] == '%' || s[i+1] == '#') {
			return i
		}
	}
	return -1
}

// Where the closing delimiter of a tag stands: in a comment its first, in an expression the first past every string literal and where its
// brackets balance, as Jinja ends a block or variable tag only while no bracket is open, so {{ {'a': 1}}} ends at its last }}
func closingAt(s, closer string, kind byte) int {
	var quote byte
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if kind != 'c' {
			if quote != 0 {
				if c == '\\' {
					i++
				} else if c == quote {
					quote = 0
				}
				continue
			}
			switch {
			case c == '\'' || c == '"':
				quote = c
				continue
			case c == '(' || c == '[' || c == '{':
				depth++
				continue
			case (c == ')' || c == ']' || c == '}') && depth > 0:
				depth--
				continue
			}
		}
		if depth == 0 && strings.HasPrefix(s[i:], closer) {
			return i
		}
	}
	return -1
}

// The endraw tag after a raw block: the tag, where the source goes on after it, and the text between
func rawEnd(src string) (chunk, int, string, error) {
	for at := 0; ; {
		i := strings.Index(src[at:], "{%")
		if i < 0 {
			return chunk{}, 0, "", fmt.Errorf("a raw block is never closed")
		}
		start := at + i
		rest := src[start+2:]
		c := chunk{kind: 'b'}
		if len(rest) > 0 && (rest[0] == '-' || rest[0] == '+') {
			c.left, rest = rest[0], rest[1:]
		}
		end := strings.Index(rest, "%}")
		if end < 0 {
			return chunk{}, 0, "", fmt.Errorf("a raw block is never closed")
		}
		body := rest[:end]
		if n := len(body); n > 0 && (body[n-1] == '-' || body[n-1] == '+') {
			c.right, body = body[n-1], body[:n-1]
		}
		if strings.TrimFunc(body, pySpace) == "endraw" {
			c.body = body
			consumed := start + 2 + len(src[start+2:]) - len(rest) + end + 2
			return c, consumed, src[:start], nil
		}
		at = start + 2
	}
}

// Applies the - and + markers and the trim_blocks and lstrip_blocks options to the text beside each tag, from the start of the template
// on, as Jinja's lexer (tokeniter) does:
//   - a - inside a tag's opening strips all whitespace before it, and inside its closing all whitespace after it;
//   - lstrip_blocks strips the whitespace before a block or comment tag, unless + opens it, when nothing but whitespace stands between it
//     and the start of its line;
//   - trim_blocks takes the newline right after a block or comment tag's %} or #}, unless + closes it, and after an endraw; never after
//     the tag opening a raw block, nor after a variable tag.
//
// A line starts at the start of the template, after a newline in the text, and where the tag before took a newline with it, as
// trim_blocks does: Jinja's line_starting is whether the last thing it read ended with a newline. So the whitespace after a newline
// trim_blocks took begins a line, though no newline is left in its text, and a block tag after it is stripped of it
func trimWhitespace(chunks []chunk, opts Options) {
	// Whether the text after the last tag read, or at the start of the template, begins a line
	starts := true
	for i := range chunks {
		c := chunks[i]
		if c.kind == 't' {
			continue
		}
		if i > 0 && chunks[i-1].kind == 't' {
			prev := &chunks[i-1]
			switch {
			case c.left == '-':
				prev.body = strings.TrimRightFunc(prev.body, pySpace)
			case c.left != '+' && opts.LStripBlocks && c.kind != 'v':
				cut := strings.LastIndexByte(prev.body, '\n') + 1
				if (cut > 0 || starts) && cut < len(prev.body) && strings.TrimFunc(prev.body[cut:], pySpace) == "" {
					prev.body = prev.body[:cut]
				}
			}
		}
		starts = false
		if i+1 < len(chunks) && chunks[i+1].kind == 't' {
			next := &chunks[i+1]
			cut := 0
			switch {
			case c.right == '-':
				cut = len(next.body) - len(strings.TrimLeftFunc(next.body, pySpace))
			case c.right != '+' && opts.TrimBlocks && c.kind != 'v' && !c.raw && strings.HasPrefix(next.body, "\n"):
				cut = 1
			}
			starts = cut > 0 && next.body[cut-1] == '\n'
			next.body = next.body[cut:]
		}
	}
}

// A token of the expression language inside a tag
type token struct {
	kind byte // 'n' name, 'i' integer, 'f' float, 's' string, 'o' operator, 'e' end
	text string
	str  string
	num  int64
	flt  float64
}

var operators = []string{"//", "**", "==", "!=", "<=", ">=", "+", "-", "*", "/", "%", "~", "<", ">", "(", ")", "[", "]", "{", "}", ",",
	":", ".", "|", "="}

// The tokens of a tag's body
func lexExpr(s string) ([]token, error) {
	var out []token
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case pySpace(r):
			i += size
		case r == '_' || unicode.IsLetter(r):
			j := i
			for j < len(s) {
				r, size := utf8.DecodeRuneInString(s[j:])
				if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
					break
				}
				j += size
			}
			out = append(out, token{kind: 'n', text: s[i:j]})
			i = j
		case r >= '0' && r <= '9':
			j := i
			isFloat := false
			for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '_') {
				j++
			}
			if j+1 < len(s) && s[j] == '.' && s[j+1] >= '0' && s[j+1] <= '9' {
				isFloat = true
				j++
				for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '_') {
					j++
				}
			}
			if j < len(s) && (s[j] == 'e' || s[j] == 'E') {
				k := j + 1
				if k < len(s) && (s[k] == '+' || s[k] == '-') {
					k++
				}
				if k < len(s) && s[k] >= '0' && s[k] <= '9' {
					isFloat = true
					for k < len(s) && s[k] >= '0' && s[k] <= '9' {
						k++
					}
					j = k
				}
			}
			literal := strings.ReplaceAll(s[i:j], "_", "")
			if isFloat {
				f, err := strconv.ParseFloat(literal, 64)
				if err != nil {
					return nil, fmt.Errorf("chat: the number %s does not read", literal)
				}
				out = append(out, token{kind: 'f', text: literal, flt: f})
			} else {
				n, err := strconv.ParseInt(literal, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("chat: the number %s does not read", literal)
				}
				out = append(out, token{kind: 'i', text: literal, num: n})
			}
			i = j
		case r == '\'' || r == '"':
			str, n, err := readString(s[i:])
			if err != nil {
				return nil, err
			}
			out = append(out, token{kind: 's', text: s[i : i+n], str: str})
			i += n
		default:
			matched := ""
			for _, op := range operators {
				if strings.HasPrefix(s[i:], op) {
					matched = op
					break
				}
			}
			if matched == "" {
				return nil, fmt.Errorf("chat: %q is no part of an expression", r)
			}
			out = append(out, token{kind: 'o', text: matched})
			i += len(matched)
		}
	}
	return append(out, token{kind: 'e'}), nil
}

// A quoted string at the start of s with Python's escapes read, and its length
func readString(s string) (string, int, error) {
	quote := s[0]
	var b strings.Builder
	for i := 1; i < len(s); {
		c := s[i]
		if c == quote {
			return b.String(), i + 1, nil
		}
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			i++
			continue
		}
		e := s[i+1]
		i += 2
		switch e {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '0':
			b.WriteByte(0)
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case '\\', '\'', '"':
			b.WriteByte(e)
		case '\n':
		case 'x', 'u', 'U':
			n := map[byte]int{'x': 2, 'u': 4, 'U': 8}[e]
			if i+n > len(s) {
				return "", 0, fmt.Errorf("chat: a string ends inside an escape")
			}
			code, err := strconv.ParseUint(s[i:i+n], 16, 32)
			if err != nil {
				return "", 0, fmt.Errorf("chat: the escape \\%c%s does not read", e, s[i:i+n])
			}
			b.WriteRune(rune(code))
			i += n
		default:
			b.WriteByte('\\')
			b.WriteByte(e)
		}
	}
	return "", 0, fmt.Errorf("chat: a string is never closed")
}
