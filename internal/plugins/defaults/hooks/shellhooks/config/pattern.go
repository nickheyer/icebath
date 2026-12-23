package config

import (
	"cmp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/dlclark/regexp2/v2"
	"github.com/dlclark/regexp2/v2/syntax"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Pattern compiles text as the regexp2 pattern a whole tool name must match for a Matcher value. regexp2 visits every rune in a class
// it folds case for, and every rune in a wide class it checks a loop against, so narrowed rewrites the pattern first to match the same
// names without either walk. When regexp2 refuses the rewrite, Pattern compiles the pattern as written, so an invalid pattern fails
// with the error regexp2 gives for it.
func Pattern(text string) (*regexp2.Regexp, error) {
	expr := `\A(?:` + text + `)\z`
	if narrow := narrowed(expr); narrow != expr {
		if re, err := regexp2.Compile(narrow, regexp2.None); err == nil {
			return re, nil
		}
	}
	return regexp2.Compile(expr, regexp2.None)
}

// wideRunes is how many runes regexp2 may visit in a class before narrowed rewrites it. regexp2 visits each rune in the ranges when it
// folds case for a class, and when it checks whether a loop over a positive set without categories or a subtraction overlaps the set
// after it. Either walk stays within microseconds below this count.
const wideRunes = 1 << 12

const (
	// anyRune is a class of every rune.
	anyRune = `[\s\S]`
	// noRune is an empty class: the rune 0 less itself.
	noRune = `[\x{0}-[\x{0}]]`
)

// scope holds the inline options in force where a pattern is read: i folds case and x skips whitespace and # comments.
type scope struct{ fold, spaced bool }

// narrowed returns expr, a regexp2 pattern compiled with no options, with every class regexp2 would walk rune by rune rewritten by
// class.narrowed to match the same runes. A pattern without a class comes back unchanged, and so does one this reader cannot follow,
// which regexp2 refuses as well.
func narrowed(expr string) string {
	if !strings.ContainsRune(expr, '[') {
		return expr
	}
	runes := []rune(expr)
	scopes := []scope{{}}
	var b strings.Builder
	for i := 0; i < len(runes); {
		s := scopes[len(scopes)-1]
		switch c := runes[i]; {
		case c == '\\':
			// An escape is the backslash and one rune, or two for a control escape such as \c[.
			end := i + 2
			if end < len(runes) && runes[i+1] == 'c' {
				end++
			}
			end = min(end, len(runes))
			b.WriteString(string(runes[i:end]))
			i = end
		case c == '(' && i+2 < len(runes) && runes[i+1] == '?' && runes[i+2] == '#':
			end := i
			for end < len(runes) && runes[end] != ')' {
				end++
			}
			end = min(end+1, len(runes))
			b.WriteString(string(runes[i:end]))
			i = end
		case s.spaced && c == '#':
			end := i
			for end < len(runes) && runes[end] != '\n' {
				end++
			}
			b.WriteString(string(runes[i:end]))
			i = end
		case c == '[':
			class, end, ok := readClass(runes, i)
			if !ok {
				return expr
			}
			b.WriteString(class.narrowed(string(runes[i:end]), s.fold))
			i = end
		case c == '(':
			next, end, opens, ok := optionHead(runes, i, s)
			switch {
			case !ok:
				scopes = append(scopes, s)
				end = i + 1
			case opens:
				scopes = append(scopes, next)
			default:
				scopes[len(scopes)-1] = next
			}
			b.WriteString(string(runes[i:end]))
			i = end
		case c == ')':
			if len(scopes) > 1 {
				scopes = scopes[:len(scopes)-1]
			}
			b.WriteRune(c)
			i++
		default:
			b.WriteRune(c)
			i++
		}
	}
	return b.String()
}

// optionHead reads the group head at runes[at], an opening parenthesis, as an option group: (? and the option letters imnsxu in
// either case, each one switched off after a hyphen and on again after a plus, closed by ) for the rest of the enclosing group or by :
// for a new group. It returns the scope in force after the head, the index just past the head, and whether the head opens a group.
// The last result is false when the head is not an option group.
func optionHead(runes []rune, at int, s scope) (scope, int, bool, bool) {
	if at+2 >= len(runes) || runes[at+1] != '?' || strings.ContainsRune(`:=!>'<(`, runes[at+2]) {
		return s, 0, false, false
	}
	on := true
	for i := at + 2; i < len(runes); i++ {
		c := runes[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		switch c {
		case '-':
			on = false
		case '+':
			on = true
		case 'i':
			s.fold = on
		case 'x':
			s.spaced = on
		case 'm', 'n', 's', 'u':
		case ')', ':':
			return s, i + 1, c == ':', true
		default:
			return s, 0, false, false
		}
	}
	return s, 0, false, false
}

// member is one member of a class: the runes lo to hi, a single rune being a range of one, or a category escape kept as written.
type member struct {
	lo, hi rune
	// category is the escape as written when the member adds a category instead of runes.
	category string
}

// class describes a bracketed class the way regexp2 reads it with no options, case folding aside.
type class struct {
	negated bool
	members []member
	// sub is the subtraction ending the class, from its hyphen to the bracket closing the subtracted class, or empty without one.
	sub string
}

// readClass reads the class opening at runes[at] the way regexp2 scans it, returning the class and the index just past it, and
// reports false where regexp2 refuses the class.
func readClass(runes []rune, at int) (class, int, bool) {
	var c class
	i := at + 1
	if i < len(runes) && runes[i] == '^' {
		c.negated = true
		i++
	}
	ranging := false
	var low rune
	for first := true; i < len(runes); first = false {
		from, ch, translated := i, runes[i], false
		i++
		switch {
		case ch == ']' && !first:
			// regexp2 closes the class even after a range start, and drops the rune that started it.
			return c, i, true
		case ch == '\\' && i < len(runes):
			switch e := runes[i]; e {
			case 'd', 'D', 's', 'S', 'w', 'W':
				if ranging {
					return c, 0, false
				}
				c.members = append(c.members, member{category: string(runes[from : i+1])})
				i++
				continue
			case 'p', 'P':
				end, ok := property(runes, i+1)
				if !ok || ranging {
					return c, 0, false
				}
				c.members = append(c.members, member{category: string(runes[from:end])})
				i = end
				continue
			case '-':
				// regexp2 adds an escaped hyphen without ending a range it started.
				c.members = append(c.members, member{lo: '-', hi: '-'})
				i++
				continue
			}
			r, end, ok := escaped(runes, i)
			if !ok {
				return c, 0, false
			}
			ch, i, translated = r, end, true
		case ch == '[' && i < len(runes) && runes[i] == ':' && !ranging:
			// regexp2 skips a POSIX bracket such as [:alpha:] here and then reads the [ as a member.
			j := i + 1
			if len(runes)-j > 1 && runes[j] == '^' {
				j++
			}
			for j < len(runes) && wordRune(runes[j]) {
				j++
			}
			if len(runes)-j >= 2 && runes[j] == ':' && runes[j+1] == ']' {
				i = j + 2
			}
		}
		switch {
		case ranging:
			ranging = false
			if ch == '[' && !translated {
				end, ok := subtraction(runes, from)
				if !ok {
					return c, 0, false
				}
				c.members = append(c.members, member{lo: low, hi: low})
				c.sub = string(runes[from-1 : end])
				i = end
				continue
			}
			if low > ch {
				return c, 0, false
			}
			c.members = append(c.members, member{lo: low, hi: ch})
		case len(runes)-i >= 2 && runes[i] == '-' && runes[i+1] != ']':
			low, ranging = ch, true
			i++
		case ch == '-' && !translated && i < len(runes) && runes[i] == '[' && !first:
			end, ok := subtraction(runes, i)
			if !ok {
				return c, 0, false
			}
			c.sub = string(runes[from:end])
			i = end
		default:
			c.members = append(c.members, member{lo: ch, hi: ch})
		}
	}
	return c, 0, false
}

// subtraction reads the subtracted class opening at runes[at], returning the index of the bracket closing the outer class, and
// reports false when regexp2 refuses the subtracted class or the outer class goes on past it.
func subtraction(runes []rune, at int) (int, bool) {
	_, end, ok := readClass(runes, at)
	if !ok || end >= len(runes) || runes[end] != ']' {
		return 0, false
	}
	return end, true
}

// property returns the index just past a \p or \P property with its name starting at runes[at], and reports false when regexp2
// refuses the form. regexp2 itself checks the name when it reads the categories.
func property(runes []rune, at int) (int, bool) {
	if at < len(runes) && runes[at] != '{' {
		return at + 1, true
	}
	if len(runes)-at < 3 {
		return 0, false
	}
	i := at + 1
	for i < len(runes) && (wordRune(runes[i]) || runes[i] == '-' || runes[i] == '=') {
		i++
	}
	if i >= len(runes) || runes[i] != '}' {
		return 0, false
	}
	return i + 1, true
}

// escaped reads the escape after a backslash, its letter at runes[at], the way regexp2 reads one standing for a single rune. It
// returns the rune and the index just past the escape, or false when regexp2 refuses the escape.
func escaped(runes []rune, at int) (rune, int, bool) {
	ch := runes[at]
	i := at + 1
	switch {
	case ch >= '0' && ch <= '7':
		value, digits := 0, 0
		for j := at; j < len(runes) && digits < 3 && runes[j] >= '0' && runes[j] <= '7'; j++ {
			value, digits = value*8+int(runes[j]-'0'), digits+1
		}
		return rune(value & 0xFF), at + digits, true
	case ch == 'x' && i < len(runes) && runes[i] == '{':
		value, j := 0, i+1
		for ; j < len(runes) && runes[j] != '}'; j++ {
			d := hexValue(runes[j])
			if d < 0 {
				return 0, 0, false
			}
			if value = value*16 + d; value > unicode.MaxRune {
				return 0, 0, false
			}
		}
		if j >= len(runes) || j == i+1 {
			return 0, 0, false
		}
		return rune(value), j + 1, true
	case ch == 'x' || ch == 'u':
		count := 2
		if ch == 'u' {
			count = 4
		}
		if len(runes)-i < count {
			return 0, 0, false
		}
		value := 0
		for _, r := range runes[i : i+count] {
			d := hexValue(r)
			if d < 0 {
				return 0, 0, false
			}
			value = value*16 + d
		}
		return rune(value), i + count, true
	case ch == 'c':
		if i >= len(runes) {
			return 0, 0, false
		}
		control := runes[i]
		if control >= 'a' && control <= 'z' {
			control -= 'a' - 'A'
		}
		if control -= '@'; control < 0 || control >= ' ' {
			return 0, 0, false
		}
		return control, i + 1, true
	}
	if j := strings.IndexRune("abefnrtv", ch); j >= 0 {
		return []rune("\a\b\x1b\f\n\r\t\v")[j], i, true
	}
	if wordRune(ch) {
		return 0, 0, false
	}
	return ch, i, true
}

// hexValue returns the value of the hexadecimal digit r, or -1 when r is not one.
func hexValue(r rune) int {
	switch {
	case r >= '0' && r <= '9':
		return int(r - '0')
	case r >= 'a' && r <= 'f':
		return int(r-'a') + 10
	case r >= 'A' && r <= 'F':
		return int(r-'A') + 10
	}
	return -1
}

// wordRune reports whether regexp2 counts r as a word rune: a letter, a nonspacing mark, a decimal digit, a connector, or a zero width
// joiner or non-joiner.
func wordRune(r rune) bool {
	return unicode.In(r, unicode.L, unicode.Mn, unicode.Nd, unicode.Pc) || r == '\u200D' || r == '\u200C'
}

// narrowed returns the class c, written as text and read under the case folding fold, rewritten when regexp2 would walk it rune by
// rune, and text otherwise.
//
// Without case folding regexp2 walks a set only when it is positive and has nothing but ranges, to check a loop against the set after
// it. A wide one becomes the rune U+D800 less the runes the set leaves out: a negated set matching the same runes but that
// surrogate, which never appears in a string.
//
// Under case folding regexp2 lowers the ranges in the set, then walks every rune in them and adds its case orbit. set follows both
// steps, and the set they leave is written so that regexp2 builds it again without folding or walking anything.
func (c class) narrowed(text string, fold bool) string {
	s, ok := c.scanned(fold)
	switch {
	case !ok || s.anything:
		return text
	case !fold:
		if s.negate || s.cats != "" || s.subbed || width(s.ranges) <= wideRunes {
			return text
		}
		return `[^\x{D800}-[^` + listed(s.ranges) + `]]`
	}
	s.lower()
	s.foldCase()
	if s.walked <= wideRunes {
		return text
	}
	return s.written(c.sub)
}

// scanned returns the set regexp2 builds while it scans the class under the case folding fold, before it lowers or folds case, and
// reports false when regexp2 refuses one of the categories in the class.
func (c class) scanned(fold bool) (*set, bool) {
	s := &set{negate: c.negated, fold: fold, tidy: true}
	for _, m := range c.members {
		if m.category == "" {
			s.add(m.lo, m.hi)
			continue
		}
		if !s.addCategory(m.category) {
			return nil, false
		}
	}
	s.subbed = c.sub != ""
	return s, true
}

// span is the runes lo to hi.
type span struct{ lo, hi rune }

// set follows the character set regexp2 builds for a class through every change regexp2 makes to it, quirks included.
type set struct {
	// ranges are the runes the set holds outside its categories.
	ranges []span
	// negate, anything and subbed are the set flags: it matches the runes it leaves out, it holds every rune, and it ends in a
	// subtraction.
	negate, anything, subbed bool
	// cats lists the category escapes that added the categories in the set, as written, and held is the set regexp2 builds when cats
	// is the whole class.
	cats string
	held *syntax.CharSet
	// fold is true when the categories are read under case folding.
	fold bool
	// tidy is true when ranges are in order and apart, the way canonicalize leaves them.
	tidy bool
	// walked counts the runes regexp2 visits while it folds case for the set.
	walked int
}

// addCategory adds the category escape text the way regexp2 does, and reports false when regexp2 refuses it. A category opposite to
// one the set holds makes the set hold every rune.
func (s *set) addCategory(text string) bool {
	if s.anything {
		return true
	}
	held, ok := categories(s.cats+text, s.fold)
	if !ok {
		return false
	}
	s.cats, s.held = s.cats+text, held
	if held.IsAnything() {
		s.makeAnything()
	}
	return true
}

// categories parses cats, category escapes as written in a class, alone in a class under the case folding fold. regexp2 adds them in
// the same order and with the same checks as in the class, and the set it builds has no range to walk.
func categories(cats string, fold bool) (*syntax.CharSet, bool) {
	options := syntax.RegexOptions(0)
	if fold {
		options = syntax.IgnoreCase
	}
	tree, err := syntax.Parse(`[`+cats+`]`, syntax.ParseOptions{RegexOptions: options})
	if err != nil {
		return nil, false
	}
	return firstSet(tree.Root)
}

// firstSet returns the first character set in a depth-first walk from node.
func firstSet(node *syntax.RegexNode) (*syntax.CharSet, bool) {
	if node == nil {
		return nil, false
	}
	if node.Set != nil {
		return node.Set, true
	}
	for _, child := range node.Children {
		if set, ok := firstSet(child); ok {
			return set, true
		}
	}
	return nil, false
}

// makeAnything marks the set as holding every rune, the way regexp2 does, which drops its categories.
func (s *set) makeAnything() {
	s.anything, s.cats, s.held = true, "", nil
	s.ranges, s.tidy = []span{{0, unicode.MaxRune}}, true
}

// add adds the runes lo to hi and canonicalizes the set the way regexp2's addRange does. Adding runes a tidy set already holds changes
// nothing, since canonicalize changes nothing more in a set it has canonicalized already.
func (s *set) add(lo, hi rune) {
	if !s.tidy {
		s.ranges = append(s.ranges, span{lo, hi})
		s.canonicalize()
		return
	}
	a := sort.Search(len(s.ranges), func(i int) bool { return s.ranges[i].hi >= lo-1 })
	b := a
	for b < len(s.ranges) && s.ranges[b].lo <= hi+1 {
		b++
	}
	if b > a && s.ranges[a].lo <= lo && hi <= s.ranges[a].hi {
		return
	}
	if b > a {
		lo, hi = min(lo, s.ranges[a].lo), max(hi, s.ranges[b-1].hi)
	}
	s.ranges = slices.Replace(s.ranges, a, b, span{lo, hi})
	s.rules()
}

// canonicalize puts the ranges in order, merges those that overlap or touch, and applies rules, the way regexp2's canonicalize does.
func (s *set) canonicalize() {
	slices.SortFunc(s.ranges, func(a, b span) int { return cmp.Compare(a.lo, b.lo) })
	merged := s.ranges[:0]
	for _, r := range s.ranges {
		if n := len(merged); n > 0 && r.lo <= merged[n-1].hi+1 {
			merged[n-1].hi = max(merged[n-1].hi, r.hi)
			continue
		}
		merged = append(merged, r)
	}
	s.ranges, s.tidy = merged, true
	s.rules()
}

// rules reshapes a positive set without a subtraction once its ranges are in order, the way regexp2's canonicalize does, in this
// order. Without categories, a set leaving out one run between its first and last rune, or leaving out only the first or only the
// last rune, turns into that run negated. A set holding every rune holds every rune for good. With categories, a set leaving out one
// rune between two ranges holds every rune when its categories hold that rune, and otherwise turns into that rune negated and drops
// its categories. A set reshaped this way goes on taking runes into the ranges it now leaves out.
func (s *set) rules() {
	n := len(s.ranges)
	if s.negate || s.subbed || n == 0 || n > 2 {
		return
	}
	first, last := s.ranges[0], s.ranges[n-1]
	if s.cats == "" {
		switch {
		case n == 2 && first.lo == 0 && last.hi >= unicode.MaxRune:
			s.ranges, s.negate = []span{{first.hi + 1, last.lo - 1}}, true
			return
		case n == 1 && first.lo == 0 && first.hi == unicode.MaxRune-1:
			s.ranges, s.negate = []span{{unicode.MaxRune, unicode.MaxRune}}, true
			return
		case n == 1 && first.lo == 1 && first.hi >= unicode.MaxRune:
			s.ranges, s.negate = []span{{0, 0}}, true
			return
		}
	}
	if n == 1 && first.lo == 0 && first.hi >= unicode.MaxRune {
		s.makeAnything()
		return
	}
	if s.cats != "" && n == 2 && first.lo == 0 && first.hi+2 == last.lo && last.hi == unicode.MaxRune {
		if gap := first.hi + 1; s.held.CharIn(gap) {
			s.makeAnything()
		} else {
			s.ranges, s.negate, s.cats, s.held = []span{{gap, gap}}, true, "", nil
		}
	}
}

// lower lowers the set the way regexp2's addLowercase does: each range holding a single rune becomes that rune lowercased, and each
// wider range gains the lowercase images regexp2's table gives its runes.
func (s *set) lower() {
	if s.anything {
		return
	}
	var wide []span
	for i, r := range s.ranges {
		if r.lo == r.hi {
			l := unicode.ToLower(r.lo)
			s.ranges[i] = span{l, l}
			continue
		}
		wide = append(wide, r)
	}
	s.tidy = false
	for _, r := range wide {
		s.lowerRange(r.lo, r.hi)
	}
	s.canonicalize()
}

// lowerRange adds the lowercase images of the runes lo to hi the way regexp2's addLowercaseRange does: every table entry the range
// meets maps the runes they share, and the image joins the set when it reaches outside the range.
func (s *set) lowerRange(lo, hi rune) {
	i := sort.Search(len(lowerings), func(i int) bool { return lowerings[i].hi >= lo })
	for ; i < len(lowerings) && lowerings[i].lo <= hi; i++ {
		l := lowerings[i]
		from, to := max(l.lo, lo), min(l.hi, hi)
		switch l.way {
		case lowerTo:
			from, to = l.by, l.by
		case lowerAdd:
			from, to = from+l.by, to+l.by
		case lowerOdd:
			from, to = from|1, to|1
		case lowerEven:
			from, to = from+from&1, to+to&1
		}
		if from < lo || to > hi {
			s.add(from, to)
		}
	}
}

// foldCase walks every rune in the ranges and adds its case orbit the way regexp2's addCaseEquivalences does. regexp2 walks the
// ranges by position, taking each range at the bounds it has when the walk reaches it, while every rune it adds canonicalizes the
// set: a rune joining two ranges shifts the ranges after them, so the walk skips one, and a rune added before the range being walked
// shifts that range, so the walk visits it again. Only the runes with an orbit add anything, so foldCase steps through those and
// counts every rune regexp2 visits.
func (s *set) foldCase() {
	if s.anything {
		return
	}
	runes := strs.Folding()
	for i := 0; i < len(s.ranges); i++ {
		r := s.ranges[i]
		s.walked += int(r.hi-r.lo) + 1
		at, _ := slices.BinarySearch(runes, r.lo)
		for ; at < len(runes) && runes[at] <= r.hi; at++ {
			for f := unicode.SimpleFold(runes[at]); f != runes[at]; f = unicode.SimpleFold(f) {
				s.add(f, f)
			}
		}
	}
}

// written returns a pattern matching the runes the set matches, for a class ending in the subtraction sub, which regexp2 builds
// without folding case or walking a range. regexp2 checks a rune against the ranges, then the categories, then the negation, then
// the subtraction, which it lowers like the class but never folds. The ranges become the rune U+D800 less the runes they leave out,
// read without case folding. The categories stay in a separate class read with case folding, so that regexp2 adds the cased letters to
// any of them the same way. The subtraction stays in a lookahead.
func (s *set) written(sub string) string {
	lead := ""
	if sub != "" {
		lead = `(?=[\s\S` + sub + `])`
	}
	if s.anything {
		if s.negate {
			return noRune
		}
		return `[\s\S` + sub + `]`
	}
	var held []string
	if len(s.ranges) > 0 {
		held = append(held, `(?-i:[^\x{D800}-[^`+listed(s.ranges)+`]])`)
	}
	if s.cats != "" {
		held = append(held, `[`+s.cats+`]`)
	}
	matched := strings.Join(held, "|")
	switch {
	case s.negate && matched == "":
		return `(?:` + lead + anyRune + `)`
	case s.negate:
		return `(?:` + lead + `(?!` + matched + `)` + anyRune + `)`
	case matched == "":
		return noRune
	}
	return `(?:` + lead + `(?:` + matched + `))`
}

// listed writes ranges as class members.
func listed(ranges []span) string {
	var b strings.Builder
	for _, r := range ranges {
		b.WriteString(`\x{` + strconv.FormatInt(int64(r.lo), 16) + `}`)
		if r.hi > r.lo {
			b.WriteString(`-\x{` + strconv.FormatInt(int64(r.hi), 16) + `}`)
		}
	}
	return b.String()
}

// width returns how many runes ranges cover.
func width(ranges []span) int {
	n := 0
	for _, r := range ranges {
		n += int(r.hi-r.lo) + 1
	}
	return n
}

// lowering is one entry in the table regexp2 lowers a range with. way picks how the runes lo to hi lower: to the rune by, by adding
// by, by setting their lowest bit, or by adding their lowest bit.
type lowering struct {
	lo, hi rune
	way    byte
	by     rune
}

// Values for lowering.way.
const (
	lowerTo = iota
	lowerAdd
	lowerOdd
	lowerEven
)

// lowerings is the table regexp2's syntax package lowers class ranges with, copied in order because regexp2 keeps it unexported.
var lowerings = [...]lowering{
	{0x0041, 0x005A, lowerAdd, 32},
	{0x00C0, 0x00DE, lowerAdd, 32},
	{0x0100, 0x012E, lowerOdd, 0},
	{0x0130, 0x0130, lowerTo, 0x0069},
	{0x0132, 0x0136, lowerOdd, 0},
	{0x0139, 0x0147, lowerEven, 0},
	{0x014A, 0x0176, lowerOdd, 0},
	{0x0178, 0x0178, lowerTo, 0x00FF},
	{0x0179, 0x017D, lowerEven, 0},
	{0x0181, 0x0181, lowerTo, 0x0253},
	{0x0182, 0x0184, lowerOdd, 0},
	{0x0186, 0x0186, lowerTo, 0x0254},
	{0x0187, 0x0187, lowerTo, 0x0188},
	{0x0189, 0x018A, lowerAdd, 205},
	{0x018B, 0x018B, lowerTo, 0x018C},
	{0x018E, 0x018E, lowerTo, 0x01DD},
	{0x018F, 0x018F, lowerTo, 0x0259},
	{0x0190, 0x0190, lowerTo, 0x025B},
	{0x0191, 0x0191, lowerTo, 0x0192},
	{0x0193, 0x0193, lowerTo, 0x0260},
	{0x0194, 0x0194, lowerTo, 0x0263},
	{0x0196, 0x0196, lowerTo, 0x0269},
	{0x0197, 0x0197, lowerTo, 0x0268},
	{0x0198, 0x0198, lowerTo, 0x0199},
	{0x019C, 0x019C, lowerTo, 0x026F},
	{0x019D, 0x019D, lowerTo, 0x0272},
	{0x019F, 0x019F, lowerTo, 0x0275},
	{0x01A0, 0x01A4, lowerOdd, 0},
	{0x01A7, 0x01A7, lowerTo, 0x01A8},
	{0x01A9, 0x01A9, lowerTo, 0x0283},
	{0x01AC, 0x01AC, lowerTo, 0x01AD},
	{0x01AE, 0x01AE, lowerTo, 0x0288},
	{0x01AF, 0x01AF, lowerTo, 0x01B0},
	{0x01B1, 0x01B2, lowerAdd, 217},
	{0x01B3, 0x01B5, lowerEven, 0},
	{0x01B7, 0x01B7, lowerTo, 0x0292},
	{0x01B8, 0x01B8, lowerTo, 0x01B9},
	{0x01BC, 0x01BC, lowerTo, 0x01BD},
	{0x01C4, 0x01C5, lowerTo, 0x01C6},
	{0x01C7, 0x01C8, lowerTo, 0x01C9},
	{0x01CA, 0x01CB, lowerTo, 0x01CC},
	{0x01CD, 0x01DB, lowerEven, 0},
	{0x01DE, 0x01EE, lowerOdd, 0},
	{0x01F1, 0x01F2, lowerTo, 0x01F3},
	{0x01F4, 0x01F4, lowerTo, 0x01F5},
	{0x01FA, 0x0216, lowerOdd, 0},
	{0x0386, 0x0386, lowerTo, 0x03AC},
	{0x0388, 0x038A, lowerAdd, 37},
	{0x038C, 0x038C, lowerTo, 0x03CC},
	{0x038E, 0x038F, lowerAdd, 63},
	{0x0391, 0x03AB, lowerAdd, 32},
	{0x03E2, 0x03EE, lowerOdd, 0},
	{0x0401, 0x040F, lowerAdd, 80},
	{0x0410, 0x042F, lowerAdd, 32},
	{0x0460, 0x0480, lowerOdd, 0},
	{0x0490, 0x04BE, lowerOdd, 0},
	{0x04C1, 0x04C3, lowerEven, 0},
	{0x04C7, 0x04C7, lowerTo, 0x04C8},
	{0x04CB, 0x04CB, lowerTo, 0x04CC},
	{0x04D0, 0x04EA, lowerOdd, 0},
	{0x04EE, 0x04F4, lowerOdd, 0},
	{0x04F8, 0x04F8, lowerTo, 0x04F9},
	{0x0531, 0x0556, lowerAdd, 48},
	{0x10A0, 0x10C5, lowerAdd, 48},
	{0x1E00, 0x1EF8, lowerOdd, 0},
	{0x1F08, 0x1F0F, lowerAdd, -8},
	{0x1F18, 0x1F1F, lowerAdd, -8},
	{0x1F28, 0x1F2F, lowerAdd, -8},
	{0x1F38, 0x1F3F, lowerAdd, -8},
	{0x1F48, 0x1F4D, lowerAdd, -8},
	{0x1F59, 0x1F59, lowerTo, 0x1F51},
	{0x1F5B, 0x1F5B, lowerTo, 0x1F53},
	{0x1F5D, 0x1F5D, lowerTo, 0x1F55},
	{0x1F5F, 0x1F5F, lowerTo, 0x1F57},
	{0x1F68, 0x1F6F, lowerAdd, -8},
	{0x1F88, 0x1F8F, lowerAdd, -8},
	{0x1F98, 0x1F9F, lowerAdd, -8},
	{0x1FA8, 0x1FAF, lowerAdd, -8},
	{0x1FB8, 0x1FB9, lowerAdd, -8},
	{0x1FBA, 0x1FBB, lowerAdd, -74},
	{0x1FBC, 0x1FBC, lowerTo, 0x1FB3},
	{0x1FC8, 0x1FCB, lowerAdd, -86},
	{0x1FCC, 0x1FCC, lowerTo, 0x1FC3},
	{0x1FD8, 0x1FD9, lowerAdd, -8},
	{0x1FDA, 0x1FDB, lowerAdd, -100},
	{0x1FE8, 0x1FE9, lowerAdd, -8},
	{0x1FEA, 0x1FEB, lowerAdd, -112},
	{0x1FEC, 0x1FEC, lowerTo, 0x1FE5},
	{0x1FF8, 0x1FF9, lowerAdd, -128},
	{0x1FFA, 0x1FFB, lowerAdd, -126},
	{0x1FFC, 0x1FFC, lowerTo, 0x1FF3},
	{0x2160, 0x216F, lowerAdd, 16},
	{0x24B6, 0x24D0, lowerAdd, 26},
	{0xFF21, 0xFF3A, lowerAdd, 32},
}
