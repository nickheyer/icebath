package lang

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/feature/plural"
	"gopkg.in/yaml.v3"
)

// One entry of a catalog: the language's words for a text, or the forms of words that follow a count
type Entry struct {
	Text  string
	Forms map[plural.Form]string
}

// Whether the entry's words follow a count
func (e Entry) Plural() bool { return e.Forms != nil }

// Words of the form, those of other when the entry has no such form. The words of an entry that is no plural
func (e Entry) Form(form plural.Form) string {
	if e.Forms == nil {
		return e.Text
	}
	if text, ok := e.Forms[form]; ok {
		return text
	}
	return e.Forms[plural.Other]
}

// Words of a language by the key of each text
type Catalog map[string]Entry

// Names of the forms of a plural as a catalog writes them, in the order of CLDR
var formNames = []struct {
	name string
	form plural.Form
}{{"zero", plural.Zero}, {"one", plural.One}, {"two", plural.Two}, {"few", plural.Few}, {"many", plural.Many}, {"other", plural.Other}}

// Name a catalog writes the form by
func FormName(form plural.Form) string {
	for _, named := range formNames {
		if named.form == form {
			return named.name
		}
	}
	return "other"
}

// Form a catalog writes by the name, false for a name of none
func FormOf(name string) (plural.Form, bool) {
	for _, named := range formNames {
		if named.name == name {
			return named.form, true
		}
	}
	return plural.Other, false
}

// Catalog of a YAML file: one mapping of keys to the words of each, or to a mapping of the forms of a plural to their words. A key whose
// words are empty is a text not translated yet, and is left out
func Parse(data []byte) (Catalog, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, Errorf("The catalog is not YAML that reads: %w", err)
	}
	out := Catalog{}
	root := &doc
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return out, nil
		}
		root = root.Content[0]
	}
	if root.Kind == 0 {
		return out, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, Errorf("A catalog is one mapping of texts to their words, and line %d holds something else.", root.Line)
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if seen[key.Value] {
			return nil, Errorf("%q is in the catalog twice, the second time on line %d.", key.Value, key.Line)
		}
		seen[key.Value] = true
		switch value.Kind {
		case yaml.ScalarNode:
			if value.Value != "" {
				out[key.Value] = Entry{Text: value.Value}
			}
		case yaml.MappingNode:
			forms := map[plural.Form]string{}
			for j := 0; j+1 < len(value.Content); j += 2 {
				name, words := value.Content[j], value.Content[j+1]
				form, known := FormOf(name.Value)
				if !known || words.Kind != yaml.ScalarNode {
					return nil, Errorf("Line %d gives %q a form named %q, and a plural has only zero, one, two, few, many and other, each "+
						"with its words.", name.Line, key.Value, name.Value)
				}
				if words.Value != "" {
					forms[form] = words.Value
				}
			}
			if len(forms) == 0 {
				continue
			}
			if _, ok := forms[plural.Other]; !ok {
				return nil, Errorf("%q on line %d has no words for other, which every plural needs.", key.Value, value.Line)
			}
			out[key.Value] = Entry{Forms: forms}
		default:
			return nil, Errorf("%q on line %d holds neither words nor the forms of a plural.", key.Value, value.Line)
		}
	}
	return out, nil
}

// A placeholder of a format: the argument it takes, counted from 1, and its verb with its flags, width and precision as fmt reads them,
// written one way whatever way the format writes them: the flags in the order # 0 + -, the width, a point and the precision, the verb; a
// width or precision read from an argument as * with that argument in brackets
type Verb struct {
	Arg  int
	Verb string
}

// Verbs fmt formats an argument with. A percent sign starts a placeholder only where fmt reads one of them after it with no space among
// its flags. Every other percent sign is a percent sign, as "70% of", "80%:" and "100%" at an end are in every language, where fmt alone
// would read the verbs "% o" and "%:" and a format cut short
const verbs = "vTtbcdoOqxXUeEfFgGspw"

// One percent sign of a format, read as fmt's doPrintf reads it from there on: the flags, an argument in brackets, a width, a precision,
// an argument in brackets again and one rune, the verb
type percent struct {
	// Where it stands in the format, through its verb for a placeholder, through the second sign for a doubled one, itself alone otherwise
	start, end int
	// A placeholder, a doubled percent sign, which fmt writes as one, or neither: a percent sign as it is written
	placeholder, doubled bool
	// Argument a placeholder's verb takes, counted from 1, and those its width and precision are read from
	arg   int
	stars []int
	// The placeholder's flags, width, precision and verb, written one way
	spec string
	verb rune
}

// Every percent sign of a format in the order they stand
func percents(format string) []percent {
	var out []percent
	end, next := len(format), 0
	for s := strings.IndexByte(format, '%'); s >= 0 && s < end; {
		found := percent{start: s, end: s + 1}
		if s+1 < end && format[s+1] == '%' {
			found.end, found.doubled = s+2, true
		} else if hole, argument, ok := placeholder(format, s, next); ok {
			found, next = hole, argument
		}
		out = append(out, found)
		at := strings.IndexByte(format[found.end:], '%')
		if at < 0 {
			break
		}
		s = found.end + at
	}
	return out
}

// The placeholder the percent sign at s starts, the argument before it being the one numbered next from 0, and the number the argument
// after it has. false where fmt reads no verb of an argument there, an argument numbered wrong, or the space flag
func placeholder(format string, s, next int) (percent, int, bool) {
	end, i := len(format), s+1
	var sharp, zero, plus, minus bool
flags:
	for ; i < end; i++ {
		switch format[i] {
		case '#':
			sharp = true
		case '0':
			zero = true
		case '+':
			plus = true
		case '-':
			minus = true
		case ' ':
			return percent{}, 0, false
		default:
			break flags
		}
	}
	hole := percent{start: s, placeholder: true}
	good := true
	// The argument in brackets at i, as fmt's argNumber reads it: the argument, where the format goes on and whether one stood there
	index := func() bool {
		if i >= end || format[i] != '[' {
			return false
		}
		closing := strings.IndexByte(format[i:], ']')
		if end-i < 3 || closing < 0 {
			i, good = i+1, false
			return false
		}
		n, isNumber, stopped := digits(format, i+1, i+closing)
		i += closing + 1
		if !isNumber || stopped != i-1 {
			good = false
			return false
		}
		if n < 1 {
			good = false
			return true
		}
		next = n - 1
		return true
	}
	// A width or a precision at i, from an argument or written out
	size := func() (string, bool) {
		if i < end && format[i] == '*' {
			i++
			next++
			hole.stars = append(hole.stars, next)
			return "*[" + strconv.Itoa(next) + "]", true
		}
		n, isNumber, stopped := digits(format, i, end)
		i = stopped
		if !isNumber {
			return "", false
		}
		return strconv.Itoa(n), true
	}
	afterIndex := index()
	star := i < end && format[i] == '*'
	width, sized := size()
	switch {
	case star:
		afterIndex = false
	case afterIndex && sized:
		good = false
	}
	precision := ""
	if i+1 < end && format[i] == '.' {
		i++
		if afterIndex {
			good = false
		}
		afterIndex = index()
		star = i < end && format[i] == '*'
		written, sized := size()
		if star {
			afterIndex = false
		}
		if !sized {
			written = "0"
		}
		precision = "." + written
	}
	if !afterIndex {
		index()
	}
	if i >= end {
		return percent{}, 0, false
	}
	verb, length := utf8.DecodeRuneInString(format[i:])
	if !good || verb == utf8.RuneError || !strings.ContainsRune(verbs, verb) {
		return percent{}, 0, false
	}
	var spec strings.Builder
	for _, flag := range []struct {
		set  bool
		char byte
	}{{sharp, '#'}, {zero, '0'}, {plus, '+'}, {minus, '-'}} {
		if flag.set {
			spec.WriteByte(flag.char)
		}
	}
	spec.WriteString(width + precision)
	spec.WriteRune(verb)
	hole.end, hole.arg, hole.spec, hole.verb = i+length, next+1, spec.String(), verb
	return hole, next + 1, true
}

// The number written at start, as fmt's parsenum reads one: it, whether digits stood there, and where they stop
func digits(format string, start, end int) (n int, isNumber bool, stopped int) {
	for stopped = start; stopped < end && '0' <= format[stopped] && format[stopped] <= '9'; stopped++ {
		if n > 1e6 {
			return 0, false, end
		}
		n, isNumber = n*10+int(format[stopped]-'0'), true
	}
	return n, isNumber, stopped
}

// Placeholders of a format in the order they stand, each with the argument it takes as fmt counts them
func Verbs(format string) []Verb {
	var out []Verb
	for _, found := range percents(format) {
		if found.placeholder {
			out = append(out, Verb{Arg: found.arg, Verb: found.spec})
		}
	}
	return out
}

// Count of the arguments a format takes: the highest that any of its placeholders names, for its verb, its width or its precision; none
// for a format without a placeholder
func Takes(format string) int {
	most := 0
	for _, found := range percents(format) {
		if !found.placeholder {
			continue
		}
		most = max(most, found.arg)
		for _, star := range found.stars {
			most = max(most, star)
		}
	}
	return most
}

// The format with each of its percent signs written as the function says, the rest as it is
func rewritten(format string, each func(found percent) string) string {
	all := percents(format)
	if len(all) == 0 {
		return format
	}
	var b strings.Builder
	b.Grow(len(format) + len(all))
	at := 0
	for _, found := range all {
		b.WriteString(format[at:found.start])
		b.WriteString(each(found))
		at = found.end
	}
	b.WriteString(format[at:])
	return b.String()
}

// Whether a translation takes the arguments of its English with the same verbs: every one of them for a text and for the other form of
// a plural, a part of them for another form of a plural, which may leave the count out. A percent sign that starts no placeholder is free
// in both: a language writes a percentage its own way, such as German's "70 %"
func Agree(english, translation string, form plural.Form, isPlural bool) bool {
	want, got := verbSet(english), verbSet(translation)
	for verb := range got {
		if !want[verb] {
			return false
		}
	}
	if isPlural && form != plural.Other {
		return true
	}
	return len(want) == len(got)
}

// Arguments and verbs of a format, each once
func verbSet(format string) map[Verb]bool {
	out := map[Verb]bool{}
	for _, verb := range Verbs(format) {
		out[verb] = true
	}
	return out
}

// Forms of a plural entry in the order of CLDR
func (e Entry) Named() []plural.Form {
	var forms []plural.Form
	for _, named := range formNames {
		if _, ok := e.Forms[named.form]; ok {
			forms = append(forms, named.form)
		}
	}
	return slices.Clip(forms)
}
