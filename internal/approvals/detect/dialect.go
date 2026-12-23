// Package detect analyzes shell commands for hardline blocks, dangerous operations, carried payloads, and approval guards.
// Rules use Python re syntax and are translated into regexp2 syntax by dialect.
package detect

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// python compiles a Python re expression into a regexp2 pattern the first time it is asked for and returns that pattern on every call.
// Nothing in this package compiles a pattern while the program starts: the first command read pays for the patterns it uses.
func python(expr string, options regexp2.RegexOptions) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(dialect(expr), options) })
}

// native compiles a Go regexp expression the first time it is asked for and returns that regexp on every call.
func native(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// matches reports whether re matches anywhere in s.
func matches(re *regexp2.Regexp, s string) bool {
	ok, err := re.MatchString(s)
	return err == nil && ok
}

// Python word characters (letters, digits, underscore) and corresponding \b / \B boundaries;
// regexp2's built-in \w includes combining marks and zero-width joiners while omitting non-decimal letter/number categories.
const (
	wordClass       = `\p{L}\p{N}_`
	wordBoundary    = `(?:(?<=[` + wordClass + `])(?![` + wordClass + `])|(?<![` + wordClass + `])(?=[` + wordClass + `]))`
	nonWordBoundary = `(?:(?<=[` + wordClass + `])(?=[` + wordClass + `])|(?<![` + wordClass + `])(?![` + wordClass + `]))`
)

// Classes that make up a Python class with \S or \W in it. regexp2 cannot join a negated class and other members in one class, so such
// a class becomes an alternation between these and a class for its other members.
const (
	spaceSet    = `[` + strs.SpaceClass + `]`
	nonSpaceSet = `[^` + strs.SpaceClass + `]`
	wordSet     = `[` + wordClass + `]`
	nonWordSet  = `[^` + wordClass + `]`
	// Every rune, and no rune at all.
	anySet = `[\s\S]`
	noSet  = `(?:(?!))`
)

// plainSpan is how many runes without another case, in a row inside one class range, are matched apart from the range with case folding
// off. regexp2 folds case in a class one rune at a time when it compiles the class, which takes tens of milliseconds for a range across
// most of Unicode. Only a rune with another case takes part in folding. Matching the long stretches between such runes apart leaves the
// class matching what it matched, and regexp2 folds only the few thousand runes that have a case.
const plainSpan = 0x1000

// stretch is a range of runes with both ends included.
type stretch struct{ lo, hi rune }

// cased lists in order the stretches where every rune with another case sits: a rune that differs from its upper, lower or simple folded
// form. Each stretch starts one rune before the first such rune in it and ends one rune after the last, and stretches fewer than
// plainSpan runes apart are joined. Every cased rune therefore sits in a stretch two runes long or longer. That matters because regexp2
// replaces a lone class character by its lowercase form, and keeps each rune in a range.
var cased = sync.OnceValue(func() []stretch {
	var runes []rune
	for _, table := range []*unicode.RangeTable{unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Uppercase, unicode.Other_Lowercase} {
		for _, r := range table.R16 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				runes = append(runes, c)
			}
		}
		for _, r := range table.R32 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				runes = append(runes, c)
			}
		}
	}
	for _, r := range unicode.CaseRanges {
		for c := rune(r.Lo); c <= rune(r.Hi); c++ {
			runes = append(runes, c)
		}
	}
	// Every fold orbit has a letter or a rune with a case mapping in it, so following each listed rune around its orbit lists every rune
	// that folds.
	for _, c := range runes {
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			runes = append(runes, f)
		}
	}
	slices.Sort(runes)
	var out []stretch
	for _, c := range runes {
		if n := len(out); n > 0 && c-1-out[n-1].hi <= plainSpan {
			out[n-1].hi = max(out[n-1].hi, c+1)
			continue
		}
		out = append(out, stretch{c - 1, c + 1})
	}
	return out
})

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
		d.out = append(d.out, spaceSet...)
		d.i += 2
	case 'S':
		d.out = append(d.out, nonSpaceSet...)
		d.i += 2
	case 'w':
		d.out = append(d.out, wordSet...)
		d.i += 2
	case 'W':
		d.out = append(d.out, nonWordSet...)
		d.i += 2
	default:
		d.out = append(d.out, d.charEscape()...)
	}
	return start
}

// charset collects the members read from a Python character class.
type charset struct {
	negated bool
	// Members left for regexp2 to fold, in regexp2 class syntax.
	items []byte
	// Long stretches without a cased rune taken out of wide ranges, in regexp2 class syntax.
	plain []byte
	// The class shorthands that were among the members.
	space, nonSpace, word, nonWord bool
}

// class translates a [...] character class, handling leading ], nested [, wide ranges, and Python \s/\S/\w/\W escapes.
func (d *dialectReader) class() {
	open := len(d.out)
	d.i++
	var c charset
	if d.i < len(d.src) && d.src[d.i] == '^' {
		c.negated = true
		d.i++
	}
	if d.i < len(d.src) && d.src[d.i] == ']' {
		c.items = append(c.items, `\]`...)
		d.i++
	}
	// An unterminated class ends with the pattern, so the tokens read into it still compile.
	for d.i < len(d.src) && d.src[d.i] != ']' {
		if !d.shorthand(d.i) {
			d.member(&c)
			continue
		}
		switch d.src[d.i+1] {
		case 's':
			c.space = true
			c.items = append(c.items, strs.SpaceClass...)
		case 'S':
			c.nonSpace = true
		case 'w':
			c.word = true
			c.items = append(c.items, wordClass...)
		case 'W':
			c.nonWord = true
		}
		d.i += 2
	}
	if d.i < len(d.src) {
		d.i++
	}
	d.out = append(d.out[:open], c.translated()...)
}

// shorthand reports whether a class escape that Python reads its own way (\s, \S, \w, \W) starts at i.
func (d *dialectReader) shorthand(i int) bool {
	return i+1 < len(d.src) && d.src[i] == '\\' && strings.IndexByte("sSwW", d.src[i+1]) >= 0
}

// member translates the class member at d.i into c: one character, or a range from it to the character after a dash.
func (d *dialectReader) member(c *charset) {
	first, lo, known := d.atom()
	if d.i+1 >= len(d.src) || d.src[d.i] != '-' || d.src[d.i+1] == ']' || d.shorthand(d.i+1) {
		c.items = append(c.items, first...)
		return
	}
	d.i++
	last, hi, ended := d.atom()
	if !known || !ended || !c.spread(lo, hi) {
		c.items = append(append(append(c.items, first...), '-'), last...)
	}
}

// atom translates the class character at d.i, returning its regexp2 text and the rune it names when it names exactly one.
func (d *dialectReader) atom() (string, rune, bool) {
	switch c := d.src[d.i]; {
	case c == '[':
		d.i++
		return `\[`, '[', true
	case c == '\\' && d.i+1 < len(d.src):
		at := d.i
		text := d.charEscape()
		r, known := escapedRune(d.src[at:d.i])
		return text, r, known
	case c == '\\':
		d.i++
		return `\\`, '\\', true
	}
	r, size := utf8.DecodeRuneInString(d.src[d.i:])
	d.i += size
	return d.src[d.i-size : d.i], r, r != utf8.RuneError || size > 1
}

// escapedRune returns the rune a Python escape sequence names inside a class, when it names exactly one.
func escapedRune(sequence string) (rune, bool) {
	switch c := sequence[1]; {
	case c == 'x' || c == 'u' || c == 'U':
		n, err := strconv.ParseUint(sequence[2:], 16, 32)
		return rune(n), err == nil && n <= unicode.MaxRune
	case c == '0':
		n, err := strconv.ParseUint(sequence[1:], 8, 32)
		return rune(n), err == nil
	case c >= '1' && c <= '9':
		return 0, false
	}
	if i := strings.IndexByte("abfnrtv", sequence[1]); i >= 0 {
		return rune("\a\b\f\n\r\t\v"[i]), true
	}
	r, size := utf8.DecodeRuneInString(sequence[1:])
	return r, 1+size == len(sequence) && !unicode.IsLetter(r) && !unicode.IsDigit(r) && (r != utf8.RuneError || size > 1)
}

// spread adds the range lo-hi to c in pieces and reports whether it did. A stretch of plainSpan or more runes without another case joins
// the members matched with case folding off, and what lies between two such stretches joins the members regexp2 folds. A range without
// such a stretch is left for the caller to write unchanged.
func (c *charset) spread(lo, hi rune) bool {
	var apart []stretch
	at := lo
	for _, run := range cased() {
		if run.lo > hi {
			break
		}
		if run.lo-at >= plainSpan {
			apart = append(apart, stretch{at, run.lo - 1})
		}
		at = max(at, run.hi+1)
	}
	if hi-at+1 >= plainSpan {
		apart = append(apart, stretch{at, hi})
	}
	if len(apart) == 0 {
		return false
	}
	at = lo
	for _, s := range apart {
		if s.lo > at {
			c.items = appendStretch(c.items, stretch{at, s.lo - 1})
		}
		c.plain = appendStretch(c.plain, s)
		at = s.hi + 1
	}
	if at <= hi {
		c.items = appendStretch(c.items, stretch{at, hi})
	}
	return true
}

// appendStretch appends s to class members in regexp2 syntax.
func appendStretch(members []byte, s stretch) []byte {
	members = strconv.AppendInt(append(members, `\x{`...), int64(s.lo), 16)
	if s.hi > s.lo {
		members = strconv.AppendInt(append(members, `}-\x{`...), int64(s.hi), 16)
	}
	return append(members, '}')
}

// translated returns the class in regexp2 syntax. A class without \S, \W or a wide range is one regexp2 class. Any other positive class
// is an alternation between its parts. Any other negated class is one class behind a lookahead for each part that class cannot express.
// With \S among the members that class is whitespace, and with \W it is the word characters: [^\S\n] is whitespace other than a newline.
// Whitespace never changes case, so the other members are subtracted inside the class. Word characters do change case, and regexp2 folds
// a class but not a subtracted class, so there a lookahead refuses the other members.
func (c *charset) translated() string {
	items, plain := string(c.items), ""
	// A caret that leads the members would negate the class they open once they move.
	moved := items
	if strings.HasPrefix(moved, "^") {
		moved = `\` + moved
	}
	if len(c.plain) > 0 {
		plain = `(?-i:[` + string(c.plain) + `])`
	}
	everything := c.nonSpace && c.space || c.nonWord && c.word
	switch {
	case !c.nonSpace && !c.nonWord && plain == "" && c.negated:
		return `[^` + items + `]`
	case !c.nonSpace && !c.nonWord && plain == "":
		return `[` + items + `]`
	case everything && c.negated:
		return noSet
	case everything:
		return anySet
	case !c.negated:
		var parts []string
		if c.nonSpace {
			parts = append(parts, nonSpaceSet)
		}
		if c.nonWord {
			parts = append(parts, nonWordSet)
		}
		if items != "" {
			parts = append(parts, `[`+moved+`]`)
		}
		if plain != "" {
			parts = append(parts, plain)
		}
		if len(parts) == 1 {
			return parts[0]
		}
		return `(?:` + strings.Join(parts, "|") + `)`
	}
	guards, eats := "", ""
	if plain != "" {
		guards = `(?!` + plain + `)`
	}
	switch {
	case c.nonSpace && items != "":
		eats = `[` + strs.SpaceClass + `-[` + moved + `]]`
	case c.nonSpace:
		eats = spaceSet
	case c.nonWord:
		eats = wordSet
		if items != "" {
			guards += `(?![` + moved + `])`
		}
	case items != "":
		eats = `[^` + items + `]`
	default:
		return `(?-i:[^` + string(c.plain) + `])`
	}
	if c.nonSpace && c.nonWord {
		guards += `(?=` + wordSet + `)`
	}
	if guards == "" {
		return eats
	}
	return `(?:` + guards + eats + `)`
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
