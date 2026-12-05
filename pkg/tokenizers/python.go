package tokenizers

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// definition is what a snapshot's Python tokenizer module states about a tiktoken rank file.
type definition struct {
	// pattern is the split pattern the module's pat_str gives.
	pattern string
	// reserved is the number of special ids the module's num_reserved_special_tokens reserves after the ranks. It is 0 when the module
	// reserves none.
	reserved int
	// chunk is the number of characters the module's TIKTOKEN_MAX_ENCODE_CHARS lets one encode call take. It is 0 when the module does not
	// set a bound.
	chunk int
	// run is the module's MAX_NO_WHITESPACES_CHARS: the run length bound for whitespace, or for other characters, in one encode call. It is
	// 0 when the module does not set a bound.
	run int
}

// definition reads what the Python tokenizer module that the settings' auto_map names states about the rank file. The module is read as
// text and never run.
func (cfg *settings) definition(src Source, name string) (definition, error) {
	if cfg.module == "" {
		return definition{}, fmt.Errorf("tokenizers: %s does not state its split pattern, and the snapshot's tokenizer_config.json does not "+
			"point to a Python tokenizer module that states one", name)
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

// pythonAssignment returns the pattern for a line that assigns a name, with an annotation or without one.
func pythonAssignment(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(name) + `[ \t]*(?::[^=\n]*)?=[ \t]*`)
}

// pythonAssigned returns the source of every expression that a line of the code assigns to a name, in the code's order: each up to the
// end of the line that closes every bracket the expression opens. A call's keyword argument matches as well, so a caller takes the first
// expression that reads as the value it wants.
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

// pythonExpression returns the start of the code up to the end of the line that closes every bracket opened before it.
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

// pythonPrefixed reports whether the text starts with a string literal's prefix letters and quote.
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

// pythonLiteral reads the string literal at the start of the text and returns its value and the bytes it spans. Raw, byte and unicode
// prefixes are read, and a formatted string is refused, since its value depends on running the code.
func pythonLiteral(s string) (string, int, error) {
	i := 0
	raw := false
	for i < len(s) && s[i] != '"' && s[i] != '\'' {
		switch s[i] {
		case 'r', 'R':
			raw = true
		case 'f', 'F':
			return "", 0, fmt.Errorf("a formatted string can't be read without running the code")
		case 'b', 'B', 'u', 'U':
		default:
			return "", 0, fmt.Errorf("%q does not start a string", s[:min(len(s), 10)])
		}
		i++
	}
	if i >= len(s) {
		return "", 0, fmt.Errorf("the string is not closed")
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
			return "", 0, fmt.Errorf("the string is not closed on its line")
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
	return "", 0, fmt.Errorf("the string is not closed")
}

// pythonEscape reads the escape sequence at the start of the text, with Python's rules for a string that is not raw.
func pythonEscape(s string) (string, int, error) {
	simple := map[byte]string{'\\': `\`, '\'': `'`, '"': `"`, 'a': "\a", 'b': "\b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v",
		'\n': ""}
	if value, ok := simple[s[1]]; ok {
		return value, 2, nil
	}
	hex := map[byte]int{'x': 2, 'u': 4, 'U': 8}
	if digits, ok := hex[s[1]]; ok {
		if len(s) < 2+digits {
			return "", 0, fmt.Errorf("the escape %q is cut short", s)
		}
		n, err := strconv.ParseUint(s[2:2+digits], 16, 32)
		if err != nil || n > utf8.MaxRune {
			return "", 0, fmt.Errorf("the escape %q is not a character", s[:2+digits])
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
		return "", 0, fmt.Errorf("a named character escape can't be read")
	}
	// Python keeps an unknown escape with its backslash.
	return s[:2], 2, nil
}

// pythonString returns the value that an expression of string literals gives: literals side by side or joined with +, in brackets or not,
// and a literal's join method called on a list or tuple of such expressions.
func pythonString(expr string) (string, error) {
	p := &pythonParser{src: expr}
	value, err := p.expression()
	if err != nil {
		return "", err
	}
	if p.skip(); p.at < len(p.src) {
		return "", fmt.Errorf("the expression continues with %q, which is not a string", p.src[p.at:min(len(p.src), p.at+20)])
	}
	return value, nil
}

// pythonParser reads an expression of string literals.
type pythonParser struct {
	src string
	at  int
}

// skip moves past whitespace, line continuations and comments.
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

// eat moves past the text when it comes next.
func (p *pythonParser) eat(text string) bool {
	p.skip()
	if strings.HasPrefix(p.src[p.at:], text) {
		p.at += len(text)
		return true
	}
	return false
}

// expression reads terms joined with +.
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

// term reads literals side by side or an expression in brackets, then any join call on it.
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
			return "", fmt.Errorf("a bracket is not closed")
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
			return "", fmt.Errorf("%q is not a string", p.src[p.at:min(len(p.src), p.at+20)])
		}
	}
	for p.eat(".join") {
		if !p.eat("(") {
			return "", fmt.Errorf("join is not called")
		}
		var closing string
		switch {
		case p.eat("["):
			closing = "]"
		case p.eat("("):
			closing = ")"
		default:
			return "", fmt.Errorf("join is not called on a list of strings")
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
					return "", fmt.Errorf("the list of strings is not closed")
				}
				break
			}
		}
		if !p.eat(")") {
			return "", fmt.Errorf("the join call is not closed")
		}
		value = strings.Join(items, value)
	}
	return value, nil
}
