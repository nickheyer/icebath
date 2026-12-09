// Package detect reads shell commands for what they would do before they run: the hardline floor no approval lifts, the dangerous
// commands that ask first, what a command carries, and the shell checks the approval gate builds on. Its rules are written in the regular
// expression syntax of Python's re module, as upstream wrote them, and dialect turns each into the syntax regexp2 compiles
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

// One rule: the pattern it matches, or the matcher that reads the text in its place where no linear pattern can, and what the command
// is then flagged as
type rule struct {
	pattern, description string
	match                func(l shell.Lexer, text string) bool
}

// One rule ready to read commands with: its compiled pattern, or its matcher when the rule has no pattern
type compiled struct {
	re          *regexp2.Regexp
	description string
	match       func(l shell.Lexer, text string) bool
}

// Rules compiled as upstream compiles them, case folded and with . reaching across lines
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

// Whether the pattern matches anywhere in s
func matches(re *regexp2.Regexp, s string) bool {
	ok, err := re.MatchString(s)
	return err == nil && ok
}

// Inside of a regular expression class holding every character strs.Space rejects: Python's \S, written where a class holds it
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

// Python's word characters, letters, numbers and the underscore, as the inside of a class, and its \b and \B over them: regexp2's own \w
// and \b count combining marks, connector punctuation and the zero width joiners as word characters and leave letter and other numbers out
const (
	wordClass       = `\p{L}\p{N}_`
	wordBoundary    = `(?:(?<=[` + wordClass + `])(?![` + wordClass + `])|(?<![` + wordClass + `])(?=[` + wordClass + `]))`
	nonWordBoundary = `(?:(?<=[` + wordClass + `])(?=[` + wordClass + `])|(?<![` + wordClass + `])(?![` + wordClass + `]))`
)

// Pattern written for Python's re module, in the syntax regexp2 compiles and matching what Python matches there. Every possessive
// quantifier (*+, ++, ?+, {m,n}+) becomes an atomic group around its atom, which keeps upstream's linear-time runs linear; (?P<name>
// and (?P=name) take .NET's spellings; \Z is \z; {,n} is {0,n}; a \u or \U escape is a \x{...} escape; \s and \S read Python's blanks,
// the U+001C to U+001F separators among them; \w, \W, \b and \B read Python's word characters; an escaped word character Python reads as itself is written bare; and a [ inside a class
// or a { that opens no quantifier is escaped, so regexp2 never reads either as syntax Python does not have
func dialect(src string) string {
	d := &dialectReader{src: src}
	for d.i < len(d.src) {
		d.sequence()
		if d.i < len(d.src) {
			// A ) that closes no group: Python refuses the pattern, and here it stays a literal
			d.out = append(d.out, `\)`...)
			d.i++
		}
	}
	return string(d.out)
}

// Translation of one pattern: the source, how far it is read, and what is written
type dialectReader struct {
	src string
	i   int
	out []byte
}

// Reads alternatives up to the ) that closes the group being read or the end of the pattern, leaving i on that )
func (d *dialectReader) sequence() {
	// Where the last atom starts in out, -1 when nothing before the next character can be repeated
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

// Writes the quantifier q after the atom at last, lazy when a ? follows it and as an atomic group around the atom when a + does. A
// quantifier with nothing to repeat is refused by Python and stays a literal here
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

// The quantifier a { at i opens, as regexp2 spells it, and how many characters it takes: {m}, {m,}, {,n}, {m,n} or {,}. Nothing when
// the { is a literal, as Python reads one that opens no quantifier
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

// Reads the group at i and returns where the atom it makes starts in out: last for a comment, which leaves the atom before it the one a
// quantifier repeats, and -1 for a setting of flags, which repeats nothing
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
		// Python's u is the default for text patterns, and regexp2 knows no such flag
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

// Reads the escape at i outside a class and returns where the atom it makes starts in out, -1 for an anchor such as \b or \A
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

// Reads a [...] class at i, with Python's reading of its first ], of a [ inside it, and of \s, \S, \w and \W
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
	// A class Python refuses as unterminated, closed so the rest of the pattern still compiles
	d.closeClass(open, body, negated, nonWord)
}

// Closes the class whose [ is at open in out and whose items start at body. A class that held \W, the characters Python reads as no word
// character, is written over wordClass: negated, the word characters less its other items; otherwise a character that is no word
// character or one of its other items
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

// The escape at i that names one character, a back reference or a class regexp2 reads as Python does, as regexp2 spells it, with i
// moved past all of it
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
		// An octal escape: \0 and up to two more octal digits
		digits := d.run(d.i+2, 2, isOctal)
		d.i += 2 + len(digits)
		return `\0` + digits
	case c >= '1' && c <= '9':
		// A back reference to a group by its number, one or two digits
		digits := d.run(d.i+2, 1, isDecimal)
		d.i += 2 + len(digits)
		return `\` + string(c) + digits
	}
	r, size := utf8.DecodeRuneInString(d.src[d.i+1:])
	d.i += 1 + size
	if r >= utf8.RuneSelf || r == '_' {
		// Python reads an escaped non-ASCII or underscore character as itself, where regexp2 refuses an escaped word character it does
		// not know. Such a character is never syntax, so it is written bare
		return string(r)
	}
	return `\` + string(r)
}

// Up to n characters of the source from i that all pass ok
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
