// Package pattern translates Oniguruma (Hugging Face) and fancy-regex (tiktoken, tekken.json, llama.cpp)
// regexes into regexp2 patterns.
package pattern

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// posixSets pairs each POSIX bracket name with its regexp2 class members. regexp2 has no category for unassigned runes, so graph and print
// are spelled out as assigned categories. graph is every rune but whitespace, controls, surrogates and unassigned runes, and print also
// matches separators.
var posixSets = [...][2]string{
	{"alnum", `\p{L}\p{M}\p{Nd}`}, {"alpha", `\p{L}\p{M}`}, {"digit", `\p{Nd}`}, {"space", `\s`}, {"upper", `\p{Lu}`}, {"lower", `\p{Ll}`},
	{"punct", `\p{P}`}, {"xdigit", hexSet}, {"word", wordSet}, {"blank", `\p{Zs}\t`}, {"cntrl", `\p{Cc}`},
	{"graph", `\p{L}\p{M}\p{N}\p{P}\p{S}\p{Cf}\p{Co}`}, {"print", `\p{L}\p{M}\p{N}\p{P}\p{S}\p{Z}\p{Cf}\p{Co}`}, {"ascii", `\x00-\x7F`},
}

// posixSet returns the regexp2 class members for the POSIX bracket name, or false if the name is unknown.
func posixSet(name string) (string, bool) {
	for _, set := range posixSets {
		if set[0] == name {
			return set[1], true
		}
	}
	return "", false
}

// longNames pairs each long Unicode category name with its regexp2 short category code.
var longNames = [...][2]string{
	{"Letter", "L"}, {"Lowercase_Letter", "Ll"}, {"Uppercase_Letter", "Lu"}, {"Titlecase_Letter", "Lt"}, {"Modifier_Letter", "Lm"},
	{"Other_Letter", "Lo"}, {"Mark", "M"}, {"Nonspacing_Mark", "Mn"}, {"Spacing_Mark", "Mc"}, {"Enclosing_Mark", "Me"}, {"Number", "N"},
	{"Decimal_Number", "Nd"}, {"Letter_Number", "Nl"}, {"Other_Number", "No"}, {"Punctuation", "P"}, {"Connector_Punctuation", "Pc"},
	{"Dash_Punctuation", "Pd"}, {"Open_Punctuation", "Ps"}, {"Close_Punctuation", "Pe"}, {"Initial_Punctuation", "Pi"},
	{"Final_Punctuation", "Pf"}, {"Other_Punctuation", "Po"}, {"Symbol", "S"}, {"Math_Symbol", "Sm"}, {"Currency_Symbol", "Sc"},
	{"Modifier_Symbol", "Sk"}, {"Other_Symbol", "So"}, {"Separator", "Z"}, {"Space_Separator", "Zs"}, {"Line_Separator", "Zl"},
	{"Paragraph_Separator", "Zp"}, {"Other", "C"}, {"Control", "Cc"}, {"Format", "Cf"}, {"Private_Use", "Co"}, {"Unassigned", "Cn"},
	{"Surrogate", "Cs"},
}

// shortName returns the regexp2 short category code for a long Unicode category name, or false if the name is not a long one.
func shortName(name string) (string, bool) {
	for _, pair := range longNames {
		if pair[0] == name {
			return pair[1], true
		}
	}
	return "", false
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
		if short, ok := shortName(name); ok {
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

// folding lists in order every rune that shares a simple case folding orbit with another rune, built on first use.
var folding = sync.OnceValue(func() []rune {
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
	// Every folding orbit holds a letter or a rune with a case mapping, so following each listed rune around its orbit reaches every rune
	// that folds.
	for _, c := range runes {
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			runes = append(runes, f)
		}
	}
	runes = slices.DeleteFunc(runes, func(c rune) bool { return unicode.SimpleFold(c) == c })
	slices.Sort(runes)
	return slices.Compact(runes)
})

// rangeFolds returns the runes outside lo-hi that share a simple case folding orbit with a rune inside it. Only runes that fold are
// visited, so a range across most of Unicode costs no more than the few thousand runes that have a case.
func rangeFolds(lo, hi rune) []rune {
	runes := folding()
	var out []rune
	for i, _ := slices.BinarySearch(runes, lo); i < len(runes) && runes[i] <= hi; i++ {
		for _, f := range folds(runes[i])[1:] {
			if f < lo || f > hi {
				out = append(out, f)
			}
		}
	}
	return out
}

// unicodeTable returns the Unicode table regexp2 reads for a category, script or property name, or nil if the name is unknown to Go.
func unicodeTable(name string) *unicode.RangeTable {
	if t := unicode.Properties[name]; t != nil {
		return t
	}
	if alias, ok := unicode.CategoryAliases[name]; ok {
		return unicode.Categories[alias]
	}
	if t := unicode.Categories[name]; t != nil {
		return t
	}
	return unicode.Scripts[name]
}

// tableFolds returns the runes outside the Unicode table regexp2 calls name that share a simple case folding orbit with a rune inside it.
func tableFolds(name string) []rune {
	t := unicodeTable(name)
	if t == nil {
		return nil
	}
	var out []rune
	for _, r := range folding() {
		if !unicode.Is(t, r) {
			continue
		}
		for _, f := range folds(r)[1:] {
			if !unicode.Is(t, f) {
				out = append(out, f)
			}
		}
	}
	return out
}

// category returns the name in a \p{name} or \P{name} escape written by escape, and whether the escape is the negated \P form.
func category(part string) (name string, negated, ok bool) {
	if len(part) > 4 && part[0] == '\\' && (part[1] == 'p' || part[1] == 'P') && part[2] == '{' && part[len(part)-1] == '}' {
		return part[3 : len(part)-1], part[1] == 'P', true
	}
	return "", false, false
}

// setFolds returns the runes outside the regexp2 class members in set that share a simple case folding orbit with a rune in set. The
// members come from the POSIX and shorthand sets in this package: categories, escapes, runes and ranges.
func setFolds(set string) []rune {
	var out []rune
	for i := 0; i < len(set); {
		n := atomLen(set, i)
		part := set[i : i+n]
		lo := single(part)
		if part[0] != '\\' {
			lo, _ = utf8.DecodeRuneInString(part)
		}
		switch name, _, named := category(part); {
		case named:
			out = append(out, tableFolds(name)...)
		case lo >= 0 && i+n+1 < len(set) && set[i+n] == '-':
			m := atomLen(set, i+n+1)
			end := set[i+n+1 : i+n+1+m]
			hi := single(end)
			if end[0] != '\\' {
				hi, _ = utf8.DecodeRuneInString(end)
			}
			out = append(out, rangeFolds(lo, hi)...)
			n += 1 + m
		case lo >= 0:
			out = append(out, folds(lo)[1:]...)
		}
		i += n
	}
	return out
}

// literals returns runes as class members that match only themselves.
func literals(runes []rune) string {
	var b strings.Builder
	for _, r := range runes {
		b.WriteString(literal(r))
	}
	return b.String()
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
	// ranged reports whether a hyphen at offset at joins the member before it to the member after it in a range.
	ranged := func(at int) bool { return at+1 < len(body) && body[at] == '-' && body[at+1] != ']' }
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
				complement = wordSet
				if body[i+1] == 'H' {
					complement = hexSet
				}
			default:
				n := atomLen(body, i)
				member := escape(body[i : i+n])
				last = single(body[i : i+n])
				switch name, negates, named := category(member); {
				case fold && named && negates:
					if complement != "" {
						return "", fmt.Errorf("pattern: class %s cannot negate two sets", cls)
					}
					complement = `\p{` + name + "}" + literals(tableFolds(name))
				case fold && named:
					items.WriteString(member + literals(tableFolds(name)))
				default:
					items.WriteString(member)
					if fold && last >= 0 && !ranged(i+n) {
						items.WriteString(literals(folds(last)[1:]))
					}
				}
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
			set, ok := posixSet(strings.TrimPrefix(name, "^"))
			if !ok {
				return "", fmt.Errorf("pattern: class %s uses unknown POSIX class %q", cls, name)
			}
			members := set
			if fold {
				members += literals(setFolds(members))
			}
			if strings.HasPrefix(name, "^") {
				if complement != "" {
					return "", fmt.Errorf("pattern: class %s cannot negate two sets", cls)
				}
				complement = members
			} else {
				items.WriteString(members)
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
		case last >= 0 && ranged(i):
			n := atomLen(body, i+1)
			part := body[i+1 : i+1+n]
			hi, end := single(part), escape(part)
			if part[0] != '\\' {
				hi, _ = utf8.DecodeRuneInString(part)
				end = literal(hi)
			}
			items.WriteString("-" + end)
			if fold && hi >= last {
				items.WriteString(literals(rangeFolds(last, hi)))
			}
			last = -1
			i += 1 + n
		default:
			r, w := utf8.DecodeRuneInString(body[i:])
			items.WriteString(literal(r))
			if fold && !ranged(i+w) {
				items.WriteString(literals(folds(r)[1:]))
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

// foldedEscape returns part, an escape already written in regexp2 syntax, as an atom matching the same runes under simple case folding.
// r is the rune the escape stands for, or negative when it stands for a set or an assertion.
func foldedEscape(part string, r rune) string {
	if name, negated, named := category(part); named {
		partners := literals(tableFolds(name))
		switch {
		case partners == "":
			return part
		case negated:
			return `[^\p{` + name + "}" + partners + "]"
		}
		return "[" + part + partners + "]"
	}
	if r < 0 {
		return part
	}
	if all := folds(r); len(all) > 1 {
		return "[" + literals(all) + "]"
	}
	return part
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

// group tracks the output start offset, case-folding state and Fancy multi-line state for an open parenthesized group.
type group struct {
	start int
	fold  bool
	multi bool
}

// options is an inline option group such as (?im) or (?x-i: read from the source pattern.
type options struct {
	// length is how many bytes the group spans in the source pattern.
	length int
	// on and off are the option letters the group turns on and off, written for regexp2 without i.
	on, off string
	// fold is 1 when the group turns case folding on, -1 when it turns it off and 0 when it leaves it alone.
	fold int
	// multi is 1 when the group turns multi-line on, -1 when it turns it off and 0 when it leaves it alone.
	multi int
	// opens reports that the group scopes the subexpression after its colon, not everything up to the end of the enclosing group.
	opens bool
}

// readOptions reads the inline option group at the start of s, and reports false when s does not start with one. The translator folds
// case itself, so the i option never reaches regexp2 and regexp2 never folds a class one rune at a time. Oniguruma's m makes the dot match
// a newline, which regexp2 calls s. Fancy's m makes ^ and $ match at line ends, which regexp2 also calls m.
func readOptions(s string, dialect Dialect) (options, bool) {
	if !strings.HasPrefix(s, "(?") {
		return options{}, false
	}
	var o options
	off, letters := false, 0
	i := 2
	for ; i < len(s); i++ {
		c := s[i]
		if c == '-' && !off {
			off = true
			continue
		}
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			break
		}
		letters++
		switch {
		case c == 'i' && off:
			o.fold = -1
		case c == 'i':
			o.fold = 1
		case c == 'm' && dialect == Oniguruma && off:
			o.off += "s"
		case c == 'm' && dialect == Oniguruma:
			o.on += "s"
		case off:
			if c == 'm' {
				o.multi = -1
			}
			o.off += string(c)
		default:
			if c == 'm' {
				o.multi = 1
			}
			o.on += string(c)
		}
	}
	if letters == 0 || i >= len(s) || s[i] != ')' && s[i] != ':' {
		return options{}, false
	}
	o.length, o.opens = i+1, s[i] == ':'
	return o, true
}

// written returns the option group for regexp2, or an empty string when regexp2 needs nothing from it.
func (o options) written() string {
	letters := o.on
	if o.off != "" {
		letters += "-" + o.off
	}
	switch {
	case o.opens:
		return "(?" + letters + ":"
	case letters != "":
		return "(?" + letters + ")"
	}
	return ""
}

// Translate converts expr from dialect into regexp2 syntax (expanding possessive quantifiers, inline (?i) case folding, and Fancy $).
func Translate(expr string, dialect Dialect) (string, error) {
	var out strings.Builder
	var groups []group
	atom := -1
	fold, multi := false, false
	wrap := func(open, shut string) {
		whole := out.String()
		out.Reset()
		out.WriteString(whole[:atom] + open + whole[atom:] + shut)
	}
	for i := 0; i < len(expr); {
		c := expr[i]
		set, isOptions := readOptions(expr[i:], dialect)
		switch {
		case isOptions:
			if set.opens {
				groups = append(groups, group{out.Len(), fold, multi})
			}
			if set.fold != 0 {
				fold = set.fold > 0
			}
			if set.multi != 0 {
				multi = set.multi > 0
			}
			if written := set.written(); written != "" {
				out.WriteString(written)
				atom = -1
			}
			i += set.length
		case c == '(':
			groups = append(groups, group{out.Len(), fold, multi})
			out.WriteByte(c)
			atom = -1
			i++
		case c == ')':
			out.WriteByte(c)
			atom = -1
			if n := len(groups); n > 0 {
				atom, fold, multi = groups[n-1].start, groups[n-1].fold, groups[n-1].multi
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
		case c == '$' && dialect == Fancy && !multi:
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
			case c == '\\' && fold:
				part = foldedEscape(escape(part), single(part))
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
