// Package detect analyzes shell commands for hardline blocks, dangerous operations, carried payloads, and approval guards.
// Rules use Python re syntax and are translated into regexp2 syntax by dialect.
package detect

import (
	"cmp"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// rule defines a pattern or custom linear-time matcher and its associated finding description.
type rule struct {
	pattern, description string
	match                func(l shell.Lexer, text string) bool
}

// compiled holds a compiled regexp2 pattern or a custom matcher function.
type compiled struct {
	re          *regexp2.Regexp
	description string
	match       func(l shell.Lexer, text string) bool
}

// compile compiles rule patterns with case-insensitivity and single-line dot matching.
func compile(rules []rule) []compiled {
	out := make([]compiled, len(rules))
	for i, r := range rules {
		out[i] = compiled{description: r.description, match: r.match}
		if r.pattern != "" {
			out[i].re = regexp2.MustCompile(dialect(r.pattern), regexp2.IgnoreCase|regexp2.Singleline)
		}
	}
	return out
}

// matches reports whether re matches anywhere in s.
func matches(re *regexp2.Regexp, s string) bool {
	ok, err := re.MatchString(s)
	return err == nil && ok
}

// nonSpaceClass builds the character-class complement of strs.Space (matching Python's \S inside [...]).
var nonSpaceClass = func() string {
	top := rune(0x1f)
	for _, r := range unicode.White_Space.R16 {
		top = max(top, rune(r.Hi))
	}
	for _, r := range unicode.White_Space.R32 {
		top = max(top, rune(r.Hi))
	}
	var b strings.Builder
	put := func(lo, hi rune) {
		if lo == hi {
			fmt.Fprintf(&b, `\x{%x}`, lo)
		} else {
			fmt.Fprintf(&b, `\x{%x}-\x{%x}`, lo, hi)
		}
	}
	from := rune(-1)
	for r := rune(0); r <= top; r++ {
		switch {
		case strs.Space(r) && from >= 0:
			put(from, r-1)
			from = -1
		case !strs.Space(r) && from < 0:
			from = r
		}
	}
	if from < 0 {
		from = top + 1
	}
	put(from, unicode.MaxRune)
	return b.String()
}()

// Python word characters (letters, digits, underscore) and corresponding \b / \B boundaries;
// regexp2's built-in \w includes combining marks and zero-width joiners while omitting non-decimal letter/number categories.
const (
	wordClass       = `\p{L}\p{N}_`
	wordBoundary    = `(?:(?<=[` + wordClass + `])(?![` + wordClass + `])|(?<![` + wordClass + `])(?=[` + wordClass + `]))`
	nonWordBoundary = `(?:(?<=[` + wordClass + `])(?=[` + wordClass + `])|(?<![` + wordClass + `])(?![` + wordClass + `]))`
)

// dialect translates Python re syntax into equivalent regexp2 (.NET) syntax.
// Possessive quantifiers become atomic groups, (?P<name> and (?P=name) convert to .NET syntax, \u/\U become \x{...},
// and \s/\S/\w/\W/\b/\B match Python's Unicode semantics.
func dialect(src string) string {
	d := &dialectReader{src: src}
	for d.i < len(d.src) {
		d.sequence()
		if d.i < len(d.src) {
			// Escape unmatched closing parens so regexp2 treats them as literals.
			d.out = append(d.out, `\)`...)
			d.i++
		}
	}
	return string(d.out)
}

// dialectReader tracks state while translating a Python regex pattern.
type dialectReader struct {
	src string
	i   int
	out []byte
}

// sequence translates alternatives up to a closing ) or end of input.
func (d *dialectReader) sequence() {
	// Byte offset in d.out of the last repeatable atom, or -1 if none.
	last := -1
	for d.i < len(d.src) {
		c := d.src[d.i]
		switch {
		case c == ')':
			return
		case c == '|':
			d.out = append(d.out, '|')
			d.i++
			last = -1
		case c == '*' || c == '+' || c == '?':
			d.i++
			d.repeat(last, string(c))
			last = -1
		case c == '{':
			if q, n := d.braces(); n > 0 {
				d.i += n
				d.repeat(last, q)
				last = -1
				continue
			}
			last = len(d.out)
			d.out = append(d.out, `\{`...)
			d.i++
		case c == '(':
			last = d.group(last)
		case c == '[':
			last = len(d.out)
			d.class()
		case c == '\\':
			last = d.escape()
		case c == '^' || c == '$':
			d.out = append(d.out, c)
			d.i++
			last = -1
		default:
			last = len(d.out)
			_, size := utf8.DecodeRuneInString(d.src[d.i:])
			d.out = append(d.out, d.src[d.i:d.i+size]...)
			d.i += size
		}
	}
}

// repeat emits quantifier q after the atom at last, wrapping possessive quantifiers in atomic groups.
func (d *dialectReader) repeat(last int, q string) {
	if last < 0 {
		d.out = append(d.out, '\\')
		d.out = append(d.out, q...)
		return
	}
	switch {
	case d.i < len(d.src) && d.src[d.i] == '+':
		d.i++
		atom := string(d.out[last:])
		d.out = append(d.out[:last], "(?>"+atom+q+")"...)
	case d.i < len(d.src) && d.src[d.i] == '?':
		d.i++
		d.out = append(d.out, q...)
		d.out = append(d.out, '?')
	default:
		d.out = append(d.out, q...)
	}
}

// braces parses a {m}, {m,}, {,n}, {m,n}, or {,} quantifier at d.i, returning the regexp2 form and consumed byte count.
func (d *dialectReader) braces() (string, int) {
	j := d.i + 1
	lo := j
	for j < len(d.src) && d.src[j] >= '0' && d.src[j] <= '9' {
		j++
	}
	low := d.src[lo:j]
	if j < len(d.src) && d.src[j] == '}' {
		if low == "" {
			return "", 0
		}
		return "{" + low + "}", j + 1 - d.i
	}
	if j >= len(d.src) || d.src[j] != ',' {
		return "", 0
	}
	j++
	hi := j
	for j < len(d.src) && d.src[j] >= '0' && d.src[j] <= '9' {
		j++
	}
	if j >= len(d.src) || d.src[j] != '}' {
		return "", 0
	}
	return "{" + cmp.Or(low, "0") + "," + d.src[hi:j] + "}", j + 1 - d.i
}

// group translates a parenthesized group at d.i and returns the output start offset of the resulting atom (or last for comments, -1 for flag setters).
func (d *dialectReader) group(last int) int {
	start := len(d.out)
	rest := d.src[d.i:]
	switch {
	case strings.HasPrefix(rest, "(?P<"):
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			end = len(rest) - 1
		}
		d.out = append(d.out, "(?<"...)
		d.out = append(d.out, rest[len("(?P<"):end+1]...)
		d.i += end + 1
	case strings.HasPrefix(rest, "(?P="):
		end := strings.IndexByte(rest, ')')
		if end < 0 {
			end = len(rest)
		}
		d.out = append(d.out, `\k<`...)
		d.out = append(d.out, rest[len("(?P="):end]...)
		d.out = append(d.out, '>')
		d.i += min(end+1, len(rest))
		return start
	case strings.HasPrefix(rest, "(?#"):
		end := strings.IndexByte(rest, ')')
		if end < 0 {
			end = len(rest) - 1
		}
		d.i += end + 1
		return last
	case strings.HasPrefix(rest, "(?("):
		end := strings.IndexByte(rest[3:], ')')
		if end < 0 {
			end = len(rest) - 4
		}
		d.out = append(d.out, rest[:3+end+1]...)
		d.i += 3 + end + 1
	case strings.HasPrefix(rest, "(?:"), strings.HasPrefix(rest, "(?="), strings.HasPrefix(rest, "(?!"), strings.HasPrefix(rest, "(?>"):
		d.out = append(d.out, rest[:3]...)
		d.i += 3
	case strings.HasPrefix(rest, "(?<="), strings.HasPrefix(rest, "(?<!"):
		d.out = append(d.out, rest[:4]...)
		d.i += 4
	case strings.HasPrefix(rest, "(?"):
		j := 2
		for j < len(rest) && strings.IndexByte("aiLmsux-", rest[j]) >= 0 {
			j++
		}
		// Python's (?u) flag is default for strings, and regexp2 omits it.
		flags := strings.ReplaceAll(rest[2:j], "u", "")
		if j < len(rest) && rest[j] == ')' {
			if flags != "" && flags != "-" {
				d.out = append(d.out, "(?"+flags+")"...)
			}
			d.i += j + 1
			return -1
		}
		d.out = append(d.out, "(?"+flags...)
		if j < len(rest) && rest[j] == ':' {
			d.out = append(d.out, ':')
			j++
		}
		d.i += j
	default:
		d.out = append(d.out, '(')
		d.i++
	}
	d.sequence()
	d.out = append(d.out, ')')
	if d.i < len(d.src) {
		d.i++
	}
	return start
}

// escape translates an escape sequence outside a character class, returning its output start offset or -1 for anchors.
func (d *dialectReader) escape() int {
	start := len(d.out)
	if d.i+1 >= len(d.src) {
		d.out = append(d.out, `\\`...)
		d.i++
		return start
	}
	switch c := d.src[d.i+1]; c {
	case 'A', 'z':
		d.out = append(d.out, '\\', c)
		d.i += 2
		return -1
	case 'b':
		d.out = append(d.out, wordBoundary...)
		d.i += 2
		return -1
	case 'B':
		d.out = append(d.out, nonWordBoundary...)
		d.i += 2
		return -1
	case 'Z':
		d.out = append(d.out, `\z`...)
		d.i += 2
		return -1
	case 's':
		d.out = append(d.out, "["+strs.SpaceClass+"]"...)
		d.i += 2
	case 'S':
		d.out = append(d.out, "[^"+strs.SpaceClass+"]"...)
		d.i += 2
	case 'w':
		d.out = append(d.out, "["+wordClass+"]"...)
		d.i += 2
	case 'W':
		d.out = append(d.out, "[^"+wordClass+"]"...)
		d.i += 2
	default:
		d.out = append(d.out, d.charEscape()...)
	}
	return start
}

// class translates a [...] character class, handling leading ], nested [, and Python \s/\S/\w/\W escapes.
func (d *dialectReader) class() {
	open := len(d.out)
	d.out = append(d.out, '[')
	d.i++
	negated := d.i < len(d.src) && d.src[d.i] == '^'
	if negated {
		d.out = append(d.out, '^')
		d.i++
	}
	body := len(d.out)
	if d.i < len(d.src) && d.src[d.i] == ']' {
		d.out = append(d.out, `\]`...)
		d.i++
	}
	nonWord := false
	for d.i < len(d.src) {
		switch c := d.src[d.i]; {
		case c == ']':
			d.i++
			d.closeClass(open, body, negated, nonWord)
			return
		case c == '[':
			d.out = append(d.out, `\[`...)
			d.i++
		case c == '\\' && d.i+1 < len(d.src) && d.src[d.i+1] == 's':
			d.out = append(d.out, strs.SpaceClass...)
			d.i += 2
		case c == '\\' && d.i+1 < len(d.src) && d.src[d.i+1] == 'S':
			d.out = append(d.out, nonSpaceClass...)
			d.i += 2
		case c == '\\' && d.i+1 < len(d.src) && d.src[d.i+1] == 'w':
			d.out = append(d.out, wordClass...)
			d.i += 2
		case c == '\\' && d.i+1 < len(d.src) && d.src[d.i+1] == 'W':
			nonWord = true
			d.i += 2
		case c == '\\' && d.i+1 < len(d.src):
			d.out = append(d.out, d.charEscape()...)
		case c == '\\':
			d.out = append(d.out, `\\`...)
			d.i++
		default:
			_, size := utf8.DecodeRuneInString(d.src[d.i:])
			d.out = append(d.out, d.src[d.i:d.i+size]...)
			d.i += size
		}
	}
	// Close unterminated character classes cleanly so remaining pattern tokens still compile.
	d.closeClass(open, body, negated, nonWord)
}

// closeClass finalizes a character class, expanding any \W items into equivalent wordClass expressions.
func (d *dialectReader) closeClass(open, body int, negated, nonWord bool) {
	if !nonWord {
		d.out = append(d.out, ']')
		return
	}
	items := string(d.out[body:])
	if strings.HasPrefix(items, "^") {
		items = `\` + items
	}
	d.out = d.out[:open]
	switch {
	case negated && items == "":
		d.out = append(d.out, "["+wordClass+"]"...)
	case negated:
		d.out = append(d.out, "["+wordClass+"-["+items+"]]"...)
	case items == "":
		d.out = append(d.out, "[^"+wordClass+"]"...)
	default:
		d.out = append(d.out, "(?:[^"+wordClass+"]|["+items+"])"...)
	}
}

// charEscape translates a single-character, hex, octal, Unicode, or backreference escape and advances d.i past it.
func (d *dialectReader) charEscape() string {
	c := d.src[d.i+1]
	switch {
	case c == 'u' || c == 'U':
		n := 4
		if c == 'U' {
			n = 8
		}
		if digits := d.run(d.i+2, n, isHex); len(digits) == n {
			d.i += 2 + n
			return `\x{` + digits + `}`
		}
	case c == 'x':
		if digits := d.run(d.i+2, 2, isHex); len(digits) == 2 {
			d.i += 4
			return `\x` + digits
		}
	case c == '0':
		// Octal escape: \0 plus up to two octal digits.
		digits := d.run(d.i+2, 2, isOctal)
		d.i += 2 + len(digits)
		return `\0` + digits
	case c >= '1' && c <= '9':
		// Numeric backreference (1 or 2 digits).
		digits := d.run(d.i+2, 1, isDecimal)
		d.i += 2 + len(digits)
		return `\` + string(c) + digits
	}
	r, size := utf8.DecodeRuneInString(d.src[d.i+1:])
	d.i += 1 + size
	if r >= utf8.RuneSelf || r == '_' {
		// Unescape non-ASCII and underscore literals since regexp2 rejects unknown escaped word characters.
		return string(r)
	}
	return `\` + string(r)
}

// run returns up to n consecutive bytes from index i that satisfy ok.
func (d *dialectReader) run(i, n int, ok func(byte) bool) string {
	j := i
	for j < len(d.src) && j-i < n && ok(d.src[j]) {
		j++
	}
	return d.src[i:j]
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func isOctal(c byte) bool {
	return c >= '0' && c <= '7'
}

func isDecimal(c byte) bool {
	return c >= '0' && c <= '9'
}
