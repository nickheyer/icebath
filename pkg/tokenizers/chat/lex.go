package chat

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Options configures Jinja whitespace stripping and newline handling.
type Options struct {
	// TrimBlocks removes the first newline after a block or comment tag.
	TrimBlocks bool
	// LStripBlocks removes leading spaces and tabs before a block or comment tag on its line.
	LStripBlocks bool
	// KeepTrailingNewline preserves a final trailing newline in the template source.
	KeepTrailingNewline bool
}

// HuggingFace configures TrimBlocks and LStripBlocks matching transformers chat templates.
var HuggingFace = Options{TrimBlocks: true, LStripBlocks: true}

// chunk represents a lexed text segment or template tag.
type chunk struct {
	kind  byte // 't' text, 'v' {{ }}, 'b' {% %}, 'c' {# #}
	body  string
	line  int
	left  byte // '-' or '+' just inside the opening delimiter
	right byte // '-' or '+' just inside the closing delimiter
	// raw marks a {% raw %} opening tag so trim_blocks leaves its trailing newline intact.
	raw bool
}

// scan tokenizes src into text and tag chunks and applies Jinja whitespace control.
// Line endings are normalized to \n and one trailing newline is stripped unless KeepTrailingNewline is set.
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
			return nil, fmt.Errorf("chat: line %d: unclosed %s", line, open)
		}
		body := rest[:end]
		// Block and comment tags support trailing '+' or '-'; variable tags only support '-' so trailing '+' remains part of the expression.
		if n := len(body); n > 0 && (body[n-1] == '-' || body[n-1] == '+' && kind != 'v') {
			c.right, body = body[n-1], body[:n-1]
		}
		c.body = body
		consumed := len(src) - len(rest) + end + len(closer)
		line += strings.Count(src[:consumed], "\n")
		src = src[consumed:]
		if kind == 'b' && strings.TrimFunc(body, strs.Space) == "raw" {
			// Jinja only recognizes -%} and %} for raw blocks; {% raw +%} is a parse error.
			if c.right == '+' {
				return nil, fmt.Errorf("chat: line %d: raw block cannot open with +%%}", line)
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

// indexTag returns the index of the next opening tag delimiter, or -1 if none exists.
func indexTag(s string) int {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '{' && (s[i+1] == '{' || s[i+1] == '%' || s[i+1] == '#') {
			return i
		}
	}
	return -1
}

// closingAt finds the matching closing delimiter in s, tracking string literals and balanced brackets outside comments.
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

// rawEnd finds the closing {% endraw %} tag and returns it, the consumed length, and the raw body.
func rawEnd(src string) (chunk, int, string, error) {
	for at := 0; ; {
		i := strings.Index(src[at:], "{%")
		if i < 0 {
			return chunk{}, 0, "", fmt.Errorf("unclosed raw block")
		}
		start := at + i
		rest := src[start+2:]
		c := chunk{kind: 'b'}
		if len(rest) > 0 && (rest[0] == '-' || rest[0] == '+') {
			c.left, rest = rest[0], rest[1:]
		}
		end := strings.Index(rest, "%}")
		if end < 0 {
			return chunk{}, 0, "", fmt.Errorf("unclosed raw block")
		}
		body := rest[:end]
		if n := len(body); n > 0 && (body[n-1] == '-' || body[n-1] == '+') {
			c.right, body = body[n-1], body[:n-1]
		}
		if strings.TrimFunc(body, strs.Space) == "endraw" {
			c.body = body
			consumed := start + 2 + len(src[start+2:]) - len(rest) + end + 2
			return c, consumed, src[:start], nil
		}
		at = start + 2
	}
}

// trimWhitespace applies '-'/'+' markers, TrimBlocks, and LStripBlocks left-to-right matching Jinja's lexer.
// When TrimBlocks strips a tag's trailing newline, the following text chunk still counts as starting a new line for LStripBlocks.
func trimWhitespace(chunks []chunk, opts Options) {
	// starts tracks whether the current position is at the beginning of a line.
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
				prev.body = strings.TrimRightFunc(prev.body, strs.Space)
			case c.left != '+' && opts.LStripBlocks && c.kind != 'v':
				cut := strings.LastIndexByte(prev.body, '\n') + 1
				if (cut > 0 || starts) && cut < len(prev.body) && strings.TrimFunc(prev.body[cut:], strs.Space) == "" {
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
				cut = len(next.body) - len(strings.TrimLeftFunc(next.body, strs.Space))
			case c.right != '+' && opts.TrimBlocks && c.kind != 'v' && !c.raw && strings.HasPrefix(next.body, "\n"):
				cut = 1
			}
			starts = cut > 0 && next.body[cut-1] == '\n'
			next.body = next.body[cut:]
		}
	}
}

// token represents a lexed expression token inside a template tag.
type token struct {
	kind byte // 'n' name, 'i' integer, 'f' float, 's' string, 'o' operator, 'e' end
	text string
	str  string
	num  int64
	flt  float64
}

var operators = []string{"//", "**", "==", "!=", "<=", ">=", "+", "-", "*", "/", "%", "~", "<", ">", "(", ")", "[", "]", "{", "}", ",",
	":", ".", "|", "="}

// lexExpr lexes a template tag body into expression tokens.
func lexExpr(s string) ([]token, error) {
	var out []token
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case strs.Space(r):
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
					return nil, fmt.Errorf("chat: %s is not a valid number", literal)
				}
				out = append(out, token{kind: 'f', text: literal, flt: f})
			} else {
				n, err := strconv.ParseInt(literal, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("chat: %s is not a valid number", literal)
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
				return nil, fmt.Errorf("chat: unexpected character %q in expression", r)
			}
			out = append(out, token{kind: 'o', text: matched})
			i += len(matched)
		}
	}
	return append(out, token{kind: 'e'}), nil
}

// readString parses a quoted string literal with Python escape sequences at the start of s.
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
				return "", 0, fmt.Errorf("chat: truncated escape sequence in string literal")
			}
			code, err := strconv.ParseUint(s[i:i+n], 16, 32)
			if err != nil {
				return "", 0, fmt.Errorf("chat: invalid escape \\%c%s", e, s[i:i+n])
			}
			b.WriteRune(rune(code))
			i += n
		default:
			b.WriteByte('\\')
			b.WriteByte(e)
		}
	}
	return "", 0, fmt.Errorf("chat: unterminated string literal")
}
