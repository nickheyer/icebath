package tokenizers

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// definition stores configuration extracted from a snapshot's Python tokenizer module for a tiktoken rank file.
type definition struct {
	// pattern is the split regex from pat_str.
	pattern string
	// reserved is the count of reserved special IDs after the rank vocabulary (num_reserved_special_tokens), or 0 if unset.
	reserved int
	// chunk is the maximum characters per encode call (TIKTOKEN_MAX_ENCODE_CHARS), or 0 if unbounded.
	chunk int
	// run is the maximum whitespace/non-whitespace run length per encode call (MAX_NO_WHITESPACES_CHARS), or 0 if unbounded.
	run int
}

// definition parses the Python tokenizer module referenced by auto_map as plain text without executing it.
func (cfg *settings) definition(src Source, name string) (definition, error) {
	if cfg.module == "" {
		return definition{}, fmt.Errorf("tokenizers: %s does not define a split pattern and tokenizer_config.json does not reference a Python tokenizer module", name)
	}
	data, err := src.Read(cfg.module)
	if err != nil {
		return definition{}, err
	}
	code := string(data)
	var def definition
	var failed error
	for _, expr := range pythonAssigned(code, "pat_str") {
		pattern, err := pythonString(expr)
		if err == nil {
			def.pattern = pattern
			break
		}
		failed = cmp.Or(failed, err)
	}
	switch {
	case def.pattern == "" && failed != nil:
		return definition{}, fmt.Errorf("tokenizers: %s: pat_str: %w", cfg.module, failed)
	case def.pattern == "":
		return definition{}, fmt.Errorf("tokenizers: %s does not assign pat_str, so the split pattern for %s is unknown", cfg.module, name)
	}
	for _, number := range []struct {
		name string
		into *int
	}{{"num_reserved_special_tokens", &def.reserved}, {"TIKTOKEN_MAX_ENCODE_CHARS", &def.chunk}, {"MAX_NO_WHITESPACES_CHARS", &def.run}} {
		for _, expr := range pythonAssigned(code, number.name) {
			if n, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(expr), "_", "")); err == nil && n >= 0 {
				*number.into = n
				break
			}
		}
	}
	return def, nil
}

// pythonAssignment matches a Python variable assignment line, with or without a type annotation.
func pythonAssignment(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(name) + `[ \t]*(?::[^=\n]*)?=[ \t]*`)
}

// pythonAssigned returns all RHS expressions assigned to name in code order, stopping each expression at its closing bracket line.
// Keyword arguments also match, so callers take the first expression that parses as the expected type.
func pythonAssigned(code, name string) []string {
	var out []string
	for _, at := range pythonAssignment(name).FindAllStringIndex(code, -1) {
		if strings.HasPrefix(code[at[1]:], "=") {
			continue
		}
		if expr, ok := pythonExpression(code[at[1]:]); ok {
			out = append(out, expr)
		}
	}
	return out
}

// pythonExpression scans from the start of rest through the newline that closes all open brackets.
func pythonExpression(rest string) (string, bool) {
	depth := 0
	for i := 0; i < len(rest); {
		switch c := rest[i]; {
		case c == '#':
			end := strings.IndexByte(rest[i:], '\n')
			if end < 0 {
				return rest, true
			}
			i += end
		case c == '\\' && i+1 < len(rest) && rest[i+1] == '\n':
			i += 2
		case c == '\n' && depth <= 0:
			return rest[:i], true
		case c == '(' || c == '[' || c == '{':
			depth++
			i++
		case c == ')' || c == ']' || c == '}':
			depth--
			i++
		case c == '"' || c == '\'' || pythonPrefixed(rest[i:]):
			_, size, err := pythonLiteral(rest[i:])
			if err != nil {
				return "", false
			}
			i += size
		default:
			i++
		}
	}
	return rest, true
}

// pythonPrefixed reports whether s begins with Python string literal prefix letters followed by a quote.
func pythonPrefixed(s string) bool {
	for i := 0; i < len(s) && i < 3; i++ {
		switch s[i] {
		case 'r', 'R', 'b', 'B', 'u', 'U', 'f', 'F':
			continue
		case '"', '\'':
			return i > 0
		}
		return false
	}
	return false
}

// pythonLiteral parses a Python string literal at the start of s and returns its decoded value and byte length.
// It supports raw, byte, and unicode prefixes and rejects f-strings.
func pythonLiteral(s string) (string, int, error) {
	i := 0
	raw := false
	for i < len(s) && s[i] != '"' && s[i] != '\'' {
		switch s[i] {
		case 'r', 'R':
			raw = true
		case 'f', 'F':
			return "", 0, fmt.Errorf("formatted string cannot be evaluated statically")
		case 'b', 'B', 'u', 'U':
		default:
			return "", 0, fmt.Errorf("%q does not start a string", s[:min(len(s), 10)])
		}
		i++
	}
	if i >= len(s) {
		return "", 0, fmt.Errorf("unterminated string literal")
	}
	quote := s[i : i+1]
	if strings.HasPrefix(s[i:], strings.Repeat(quote, 3)) {
		quote = strings.Repeat(quote, 3)
	}
	i += len(quote)
	var out strings.Builder
	for i < len(s) {
		if strings.HasPrefix(s[i:], quote) {
			return out.String(), i + len(quote), nil
		}
		c := s[i]
		if c == '\n' && len(quote) == 1 {
			return "", 0, fmt.Errorf("unterminated single-line string literal")
		}
		if c != '\\' || i+1 >= len(s) {
			out.WriteByte(c)
			i++
			continue
		}
		if raw {
			out.WriteString(s[i : i+2])
			i += 2
			continue
		}
		value, size, err := pythonEscape(s[i:])
		if err != nil {
			return "", 0, err
		}
		out.WriteString(value)
		i += size
	}
	return "", 0, fmt.Errorf("unterminated string literal")
}

// pythonEscape decodes one backslash escape sequence at the start of a non-raw Python string.
func pythonEscape(s string) (string, int, error) {
	simple := map[byte]string{'\\': `\`, '\'': `'`, '"': `"`, 'a': "\a", 'b': "\b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v",
		'\n': ""}
	if value, ok := simple[s[1]]; ok {
		return value, 2, nil
	}
	hex := map[byte]int{'x': 2, 'u': 4, 'U': 8}
	if digits, ok := hex[s[1]]; ok {
		if len(s) < 2+digits {
			return "", 0, fmt.Errorf("truncated escape %q", s)
		}
		n, err := strconv.ParseUint(s[2:2+digits], 16, 32)
		if err != nil || n > utf8.MaxRune {
			return "", 0, fmt.Errorf("invalid character escape %q", s[:2+digits])
		}
		return string(rune(n)), 2 + digits, nil
	}
	if s[1] >= '0' && s[1] <= '7' {
		end := 2
		for end < len(s) && end < 4 && s[end] >= '0' && s[end] <= '7' {
			end++
		}
		n, _ := strconv.ParseUint(s[1:end], 8, 32)
		return string(rune(n)), end, nil
	}
	if s[1] == 'N' {
		return "", 0, fmt.Errorf("named character escapes are not supported")
	}
	// Python preserves unrecognized backslash escapes verbatim.
	return s[:2], 2, nil
}

// pythonString evaluates static string expressions (adjacent/+-joined literals, parenthesized groups, and .join on lists/tuples).
func pythonString(expr string) (string, error) {
	p := &pythonParser{src: expr}
	value, err := p.expression()
	if err != nil {
		return "", err
	}
	if p.skip(); p.at < len(p.src) {
		return "", fmt.Errorf("unexpected trailing token %q in string expression", p.src[p.at:min(len(p.src), p.at+20)])
	}
	return value, nil
}

// pythonParser parses static Python string expressions.
type pythonParser struct {
	src string
	at  int
}

// skip advances past whitespace, line continuations, and comments.
func (p *pythonParser) skip() {
	for p.at < len(p.src) {
		switch c := p.src[p.at]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			p.at++
		case c == '\\' && p.at+1 < len(p.src) && p.src[p.at+1] == '\n':
			p.at += 2
		case c == '#':
			end := strings.IndexByte(p.src[p.at:], '\n')
			if end < 0 {
				p.at = len(p.src)
			} else {
				p.at += end
			}
		default:
			return
		}
	}
}

// eat consumes text if it appears next after skipping whitespace and comments.
func (p *pythonParser) eat(text string) bool {
	p.skip()
	if strings.HasPrefix(p.src[p.at:], text) {
		p.at += len(text)
		return true
	}
	return false
}

// expression parses terms joined by '+'.
func (p *pythonParser) expression() (string, error) {
	value, err := p.term()
	if err != nil {
		return "", err
	}
	for p.eat("+") {
		next, err := p.term()
		if err != nil {
			return "", err
		}
		value += next
	}
	return value, nil
}

// term parses adjacent literals or a parenthesized expression, followed by any .join calls.
func (p *pythonParser) term() (string, error) {
	p.skip()
	var value string
	switch {
	case p.eat("("):
		inner, err := p.expression()
		if err != nil {
			return "", err
		}
		if !p.eat(")") {
			return "", fmt.Errorf("unclosed '(' in string expression")
		}
		value = inner
	default:
		read := false
		for {
			p.skip()
			if p.at >= len(p.src) || p.src[p.at] != '"' && p.src[p.at] != '\'' && !pythonPrefixed(p.src[p.at:]) {
				break
			}
			literal, size, err := pythonLiteral(p.src[p.at:])
			if err != nil {
				return "", err
			}
			value += literal
			p.at += size
			read = true
		}
		if !read {
			return "", fmt.Errorf("expected string literal at %q", p.src[p.at:min(len(p.src), p.at+20)])
		}
	}
	for p.eat(".join") {
		if !p.eat("(") {
			return "", fmt.Errorf("expected '(' after .join")
		}
		var closing string
		switch {
		case p.eat("["):
			closing = "]"
		case p.eat("("):
			closing = ")"
		default:
			return "", fmt.Errorf("expected '[' or '(' argument to .join")
		}
		var items []string
		for !p.eat(closing) {
			item, err := p.expression()
			if err != nil {
				return "", err
			}
			items = append(items, item)
			if !p.eat(",") {
				if !p.eat(closing) {
					return "", fmt.Errorf("unclosed string list in .join")
				}
				break
			}
		}
		if !p.eat(")") {
			return "", fmt.Errorf("unclosed .join() call")
		}
		value = strings.Join(items, value)
	}
	return value, nil
}
