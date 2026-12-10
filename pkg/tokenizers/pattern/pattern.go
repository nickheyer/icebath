// Package pattern translates Oniguruma (Hugging Face) and fancy-regex (tiktoken, tekken.json, llama.cpp)
// regexes into regexp2 patterns.
package pattern

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
)

// Dialect selects the source regex dialect.
type Dialect int

const (
	// Oniguruma enables multiline ^/$ anchors, \h, POSIX character classes, and class intersections.
	Oniguruma Dialect = iota
	// Fancy matches Rust fancy-regex semantics (^/$ anchored to start/end of input).
	Fancy
)

// Compile translates expr in dialect and compiles it with regexp2.
func Compile(expr string, dialect Dialect) (*regexp2.Regexp, error) {
	translated, err := Translate(expr, dialect)
	if err != nil {
		return nil, err
	}
	options := regexp2.None
	if dialect == Oniguruma {
		options = regexp2.Multiline
	}
	re, err := regexp2.Compile(translated, options)
	if err != nil {
		return nil, fmt.Errorf("pattern: failed to compile %q: %w", expr, err)
	}
	return re, nil
}

// Find returns ordered, non-overlapping [start, end] byte match ranges for re in s.
func Find(re *regexp2.Regexp, s string) ([][2]int, error) {
	found, err := re.FindAllStringIndex(s, -1)
	if err != nil {
		return nil, fmt.Errorf("pattern: %s: %w", re.String(), err)
	}
	out := make([][2]int, 0, len(found))
	for _, m := range found {
		out = append(out, [2]int{m[0], m[1]})
	}
	return out, nil
}

// Unicode regex character class expansions shared across dialects.
const (
	wordSet = `\p{L}\p{M}\p{Nd}\p{Pc}`
	hexSet  = `0-9a-fA-F`
)

var posixSets = map[string]string{
	"alnum": `\p{L}\p{M}\p{Nd}`, "alpha": `\p{L}\p{M}`, "digit": `\p{Nd}`, "space": `\s`, "upper": `\p{Lu}`, "lower": `\p{Ll}`,
	"punct": `\p{P}`, "xdigit": hexSet, "word": wordSet, "blank": `\p{Zs}\t`, "cntrl": `\p{Cc}`, "graph": `^\s\p{Cc}\p{Cn}\p{Cs}`,
	"print": `^\p{Cc}\p{Cn}\p{Cs}`, "ascii": `\x00-\x7F`,
}

// longNames maps long Unicode category names to regexp2 short category codes.
var longNames = map[string]string{
	"Letter": "L", "Lowercase_Letter": "Ll", "Uppercase_Letter": "Lu", "Titlecase_Letter": "Lt", "Modifier_Letter": "Lm",
	"Other_Letter": "Lo", "Mark": "M", "Nonspacing_Mark": "Mn", "Spacing_Mark": "Mc", "Enclosing_Mark": "Me", "Number": "N",
	"Decimal_Number": "Nd", "Letter_Number": "Nl", "Other_Number": "No", "Punctuation": "P", "Connector_Punctuation": "Pc",
	"Dash_Punctuation": "Pd", "Open_Punctuation": "Ps", "Close_Punctuation": "Pe", "Initial_Punctuation": "Pi", "Final_Punctuation": "Pf",
	"Other_Punctuation": "Po", "Symbol": "S", "Math_Symbol": "Sm", "Currency_Symbol": "Sc", "Modifier_Symbol": "Sk", "Other_Symbol": "So",
	"Separator": "Z", "Space_Separator": "Zs", "Line_Separator": "Zl", "Paragraph_Separator": "Zp", "Other": "C", "Control": "Cc",
	"Format": "Cf", "Private_Use": "Co", "Unassigned": "Cn", "Surrogate": "Cs",
}

// atomLen returns the byte length of the regex atom (escape, character class, or single rune) at expr[i:].
func atomLen(expr string, i int) int {
	switch expr[i] {
	case '\\':
		if i+1 >= len(expr) {
			return 1
		}
		_, w := utf8.DecodeRuneInString(expr[i+1:])
		n := 1 + w
		if c := expr[i+1]; (c == 'p' || c == 'P' || c == 'x' || c == 'k' || c == 'g') && i+n < len(expr) && (expr[i+n] == '{' || expr[i+n] == '<') {
			if end := strings.IndexAny(expr[i+n:], "}>"); end >= 0 {
				n += end + 1
			}
		} else if (c == 'p' || c == 'P') && i+n < len(expr) {
			_, w := utf8.DecodeRuneInString(expr[i+n:])
			n += w
		} else if c == 'x' && i+n+1 < len(expr) && isHex(expr[i+n]) && isHex(expr[i+n+1]) {
			n += 2
		} else if c == 'u' && i+n+3 < len(expr) && isHex(expr[i+n]) && isHex(expr[i+n+1]) && isHex(expr[i+n+2]) && isHex(expr[i+n+3]) {
			n += 4
		}
		return n
	case '[':
		j := i + 1
		if j < len(expr) && expr[j] == '^' {
			j++
		}
		if j < len(expr) && expr[j] == ']' {
			j++
		}
		for depth := 1; j < len(expr) && depth > 0; j++ {
			switch expr[j] {
			case '\\':
				j++
			case '[':
				depth++
			case ']':
				depth--
			}
		}
		return min(j, len(expr)) - i
	}
	_, w := utf8.DecodeRuneInString(expr[i:])
	return w
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// escape converts \x{...}, \pL, and long Unicode category escapes into regexp2 syntax.
func escape(part string) string {
	switch {
	case strings.HasPrefix(part, `\x{`) && strings.HasSuffix(part, "}"):
		n, err := strconv.ParseUint(part[3:len(part)-1], 16, 32)
		if err != nil {
			return part
		}
		return literal(rune(n))
	case (strings.HasPrefix(part, `\p{`) || strings.HasPrefix(part, `\P{`)) && strings.HasSuffix(part, "}"):
		name := part[3 : len(part)-1]
		negated := part[1] == 'P'
		if strings.HasPrefix(name, "^") {
			name, negated = name[1:], !negated
		}
		if short, ok := longNames[name]; ok {
			name = short
		}
		if negated {
			return `\P{` + name + "}"
		}
		return `\p{` + name + "}"
	case len(part) >= 3 && (part[1] == 'p' || part[1] == 'P') && part[2] != '{':
		return part[:2] + "{" + part[2:] + "}"
	}
	return part
}

// single decodes a single-character escape sequence, or returns -1 for class/multi-character escapes.
func single(part string) rune {
	if len(part) < 2 || part[0] != '\\' {
		return -1
	}
	switch c := part[1]; {
	case c == 'x' && strings.HasPrefix(part, `\x{`) && strings.HasSuffix(part, "}"):
		n, err := strconv.ParseUint(part[3:len(part)-1], 16, 32)
		if err != nil {
			return -1
		}
		return rune(n)
	case (c == 'x' && len(part) == 4) || (c == 'u' && len(part) == 6):
		n, err := strconv.ParseUint(part[2:], 16, 32)
		if err != nil {
			return -1
		}
		return rune(n)
	case c == 't':
		return '\t'
	case c == 'n':
		return '\n'
	case c == 'r':
		return '\r'
	case c == 'f':
		return '\f'
	case c == 'v':
		return '\v'
	case c == 'a':
		return '\a'
	case c == 'e':
		return 0x1B
	case len(part) == 2 && !unicode.IsLetter(rune(c)) && !unicode.IsDigit(rune(c)):
		return rune(c)
	}
	return -1
}

// literal escapes r so it matches only itself in a regex or character class.
func literal(r rune) string {
	if r < 128 && strings.ContainsRune(`\.+*?()|[]{}^$#&-~ `, r) {
		return `\` + string(r)
	}
	if r < 32 || r == 127 {
		return fmt.Sprintf(`\x%02X`, r)
	}
	return string(r)
}

// folds returns r followed by all runes equivalent to r under Unicode simple case folding.
func folds(r rune) []rune {
	out := []rune{r}
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		out = append(out, f)
	}
	return out
}

// translateClass converts a character class to regexp2 syntax, expanding \w/\h, POSIX brackets, intersections, and case folds.
func translateClass(cls string, fold bool) (string, error) {
	body := cls[1 : len(cls)-1]
	negated := strings.HasPrefix(body, "^")
	if negated {
		body = body[1:]
	}
	var items strings.Builder
	complement, minus := "", ""
	var last rune = -1
	for i := 0; i < len(body); {
		switch {
		case body[i] == '\\' && i+1 < len(body):
			switch body[i+1] {
			case 'w':
				items.WriteString(wordSet)
			case 'h':
				items.WriteString(hexSet)
			case 'W', 'H':
				if complement != "" {
					return "", fmt.Errorf("pattern: class %s cannot negate two sets", cls)
				}
				complement = map[byte]string{'W': wordSet, 'H': hexSet}[body[i+1]]
			default:
				n := atomLen(body, i)
				items.WriteString(escape(body[i : i+n]))
				last = single(body[i : i+n])
				i += n
				continue
			}
			last = -1
			i += 2
		case strings.HasPrefix(body[i:], "[:"):
			end := strings.Index(body[i:], ":]")
			if end < 0 {
				return "", fmt.Errorf("pattern: class %s has an unclosed POSIX bracket", cls)
			}
			name := body[i+2 : i+end]
			set, ok := posixSets[strings.TrimPrefix(name, "^")]
			if !ok {
				return "", fmt.Errorf("pattern: class %s uses unknown POSIX class %q", cls, name)
			}
			if strings.HasPrefix(name, "^") || strings.HasPrefix(set, "^") {
				if complement != "" {
					return "", fmt.Errorf("pattern: class %s cannot negate two sets", cls)
				}
				complement = strings.TrimPrefix(set, "^")
			} else {
				items.WriteString(set)
			}
			last = -1
			i += end + 2
		case strings.HasPrefix(body[i:], "&&[^"):
			n := atomLen(body, i+2)
			inner, err := translateClass(body[i+2:i+2+n], fold)
			if err != nil {
				return "", err
			}
			if i+2+n != len(body) || minus != "" || strings.Contains(inner, "-[") {
				return "", fmt.Errorf("pattern: class %s cannot intersect multiple negated classes", cls)
			}
			minus = "[" + inner[2:]
			i += 2 + n
		case strings.HasPrefix(body[i:], "&&"):
			return "", fmt.Errorf("pattern: class %s can only intersect with a negated class", cls)
		case body[i] == '[':
			n := atomLen(body, i)
			inner, err := translateClass(body[i:i+n], fold)
			if err != nil {
				return "", err
			}
			if strings.HasPrefix(inner, "[^") || strings.Contains(inner, "-[") {
				return "", fmt.Errorf("pattern: class %s nests a negated class", cls)
			}
			items.WriteString(inner[1 : len(inner)-1])
			last = -1
			i += n
		case body[i] == ']':
			items.WriteString(`\]`)
			last = -1
			i++
		case body[i] == '-' && last >= 0 && i+1 < len(body) && body[i+1] != ']':
			n := atomLen(body, i+1)
			part := body[i+1 : i+1+n]
			hi, end := single(part), escape(part)
			if part[0] != '\\' {
				hi, _ = utf8.DecodeRuneInString(part)
				end = literal(hi)
			}
			items.WriteString("-" + end)
			if fold && hi >= last && hi-last < 128 {
				for r := last; r <= hi; r++ {
					for _, f := range folds(r)[1:] {
						items.WriteString(literal(f))
					}
				}
			}
			last = -1
			i += 1 + n
		default:
			r, w := utf8.DecodeRuneInString(body[i:])
			items.WriteString(literal(r))
			if fold && (i+w >= len(body) || body[i+w] != '-') {
				for _, f := range folds(r)[1:] {
					items.WriteString(literal(f))
				}
			}
			last = r
			i += w
		}
	}
	set := items.String()
	if complement == "" {
		out := "["
		if negated {
			out += "^"
		}
		out += set
		if minus != "" {
			out += "-" + minus
		}
		return out + "]", nil
	}
	if minus != "" {
		return "", fmt.Errorf("pattern: class %s cannot both negate a set and intersect", cls)
	}
	rest := "[" + complement + "]"
	if set != "" {
		rest = "[" + complement + "-[" + set + "]]"
	}
	if negated {
		return rest, nil
	}
	return `[\s\S-` + rest + "]", nil
}

// intervalLen returns the byte length of a counted repetition like {2,5} at the start of s, or 0 if invalid.
func intervalLen(s string) int {
	i := 1
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == ',') {
		i++
	}
	if i < len(s) && i > 1 && s[i] == '}' {
		return i + 1
	}
	return 0
}

// group tracks the output start offset and active case-folding state for an open parenthesized group.
type group struct {
	start int
	fold  bool
}

// Translate converts expr from dialect into regexp2 syntax (expanding possessive quantifiers, inline (?i) case folding, and Fancy $).
func Translate(expr string, dialect Dialect) (string, error) {
	var out strings.Builder
	var groups []group
	atom := -1
	fold := false
	wrap := func(open, shut string) {
		whole := out.String()
		out.Reset()
		out.WriteString(whole[:atom] + open + whole[atom:] + shut)
	}
	for i := 0; i < len(expr); {
		c := expr[i]
		switch {
		case strings.HasPrefix(expr[i:], "(?i)"):
			fold = true
			i += 4
		case strings.HasPrefix(expr[i:], "(?-i)"):
			fold = false
			i += 5
		case strings.HasPrefix(expr[i:], "(?i:"):
			groups = append(groups, group{out.Len(), fold})
			fold = true
			out.WriteString("(?:")
			atom = -1
			i += 4
		case strings.HasPrefix(expr[i:], "(?-i:"):
			groups = append(groups, group{out.Len(), fold})
			fold = false
			out.WriteString("(?:")
			atom = -1
			i += 5
		case c == '(':
			groups = append(groups, group{out.Len(), fold})
			out.WriteByte(c)
			atom = -1
			i++
		case c == ')':
			out.WriteByte(c)
			atom = -1
			if n := len(groups); n > 0 {
				atom, fold = groups[n-1].start, groups[n-1].fold
				groups = groups[:n-1]
			}
			i++
		case (c == '?' || c == '*' || c == '+') && atom >= 0:
			if i+1 < len(expr) && expr[i+1] == '+' {
				wrap("(?>", string(c)+")")
				i += 2
				continue
			}
			out.WriteByte(c)
			i++
			if i < len(expr) && expr[i] == '?' {
				out.WriteByte('?')
				i++
			}
		case c == '{' && atom >= 0 && intervalLen(expr[i:]) > 0:
			n := intervalLen(expr[i:])
			if i+n < len(expr) && expr[i+n] == '+' {
				wrap("(?>", expr[i:i+n]+")")
				i += n + 1
				continue
			}
			out.WriteString(expr[i : i+n])
			i += n
		case c == '$' && dialect == Fancy:
			out.WriteString(`\z`)
			atom = -1
			i++
		case c == '|' || c == '^' || c == '$':
			out.WriteByte(c)
			atom = -1
			i++
		default:
			n := atomLen(expr, i)
			part := expr[i : i+n]
			switch {
			case part == `\w`:
				part = "[" + wordSet + "]"
			case part == `\W`:
				part = "[^" + wordSet + "]"
			case part == `\h` && dialect == Oniguruma:
				part = "[" + hexSet + "]"
			case part == `\H` && dialect == Oniguruma:
				part = "[^" + hexSet + "]"
			case c == '[' && n > 1 && part[n-1] == ']':
				var err error
				if part, err = translateClass(part, fold); err != nil {
					return "", err
				}
			case c == '\\':
				part = escape(part)
			case fold:
				r, _ := utf8.DecodeRuneInString(part)
				if all := folds(r); len(all) > 1 {
					var b strings.Builder
					b.WriteByte('[')
					for _, f := range all {
						b.WriteString(literal(f))
					}
					part = b.String() + "]"
				}
			}
			atom = out.Len()
			out.WriteString(part)
			i += n
		}
	}
	return out.String(), nil
}
