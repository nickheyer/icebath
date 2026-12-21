package lang

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/feature/plural"
	"gopkg.in/yaml.v3"
)

// Entry represents a catalog translation, either a single string or count-based plural forms.
type Entry struct {
	Text  string
	Forms map[plural.Form]string
}

// Plural reports whether the entry defines plural forms.
func (e Entry) Plural() bool { return e.Forms != nil }

// Form returns the translation for form, falling back to plural.Other or the singular text.
func (e Entry) Form(form plural.Form) string {
	if e.Forms == nil {
		return e.Text
	}
	if text, ok := e.Forms[form]; ok {
		return text
	}
	return e.Forms[plural.Other]
}

// Catalog maps translation keys to entries for a single language.
type Catalog map[string]Entry

// formNames lists plural form keys in CLDR order.
var formNames = []struct {
	name string
	form plural.Form
}{{"zero", plural.Zero}, {"one", plural.One}, {"two", plural.Two}, {"few", plural.Few}, {"many", plural.Many}, {"other", plural.Other}}

// FormName returns the catalog key name for form.
func FormName(form plural.Form) string {
	for _, named := range formNames {
		if named.form == form {
			return named.name
		}
	}
	return "other"
}

// FormOf parses a plural form name, returning false if unknown.
func FormOf(name string) (plural.Form, bool) {
	for _, named := range formNames {
		if named.name == name {
			return named.form, true
		}
	}
	return plural.Other, false
}

// Parse decodes a YAML catalog mapping keys to translations or plural-form maps.
// Empty values represent untranslated entries and are omitted.
func Parse(data []byte) (Catalog, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, Errorf("The catalog is not valid YAML: %w", err)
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
		return nil, Errorf("A catalog must be a YAML mapping, but line %d is not.", root.Line)
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if seen[key.Value] {
			return nil, Errorf("Duplicate catalog key %q on line %d.", key.Value, key.Line)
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
					return nil, Errorf("Line %d gives entry %q invalid plural form %q. Valid forms are zero, one, two, few, many, and other.",
						name.Line, key.Value, name.Value)
				}
				if words.Value != "" {
					forms[form] = words.Value
				}
			}
			if len(forms) == 0 {
				continue
			}
			if _, ok := forms[plural.Other]; !ok {
				return nil, Errorf("Plural entry %q on line %d is missing the required 'other' form.", key.Value, value.Line)
			}
			out[key.Value] = Entry{Forms: forms}
		default:
			return nil, Errorf("Entry %q on line %d must be a string or a plural-form mapping.", key.Value, value.Line)
		}
	}
	return out, nil
}

// Verb describes a normalized fmt placeholder with its 1-based argument index and canonical verb specification.
type Verb struct {
	Arg  int
	Verb string
}

// verbs lists fmt conversion verbs. A '%' only starts a placeholder when followed by a valid verb without a space flag,
// preserving literal percentages like "70% of" or "100%".
const verbs = "vTtbcdoOqxXUeEfFgGspw"

// percent describes a parsed '%' sequence in a format string.
type percent struct {
	// Byte span [start, end) in the format string.
	start, end int
	// Whether this sequence is an argument placeholder or a doubled "%%".
	placeholder, doubled bool
	// 1-based argument index for the verb and any dynamic '*' width or precision.
	arg   int
	stars []int
	// Canonical flags, width, precision, and verb.
	spec string
	verb rune
}

// percents returns every '%' sequence in format in source order.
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

// placeholder parses a fmt placeholder starting at s given the 0-based next argument index.
// It returns false for literal '%' sequences or invalid indices.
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
	// Parse an explicit "[n]" argument index at i.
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
	// Parse a literal or '*' width or precision at i.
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
	spec.WriteString(width)
	spec.WriteString(precision)
	spec.WriteRune(verb)
	hole.end, hole.arg, hole.spec, hole.verb = i+length, next+1, spec.String(), verb
	return hole, next + 1, true
}

// digits parses a non-negative integer starting at start.
func digits(format string, start, end int) (n int, isNumber bool, stopped int) {
	for stopped = start; stopped < end && '0' <= format[stopped] && format[stopped] <= '9'; stopped++ {
		if n > 1e6 {
			return 0, false, end
		}
		n, isNumber = n*10+int(format[stopped]-'0'), true
	}
	return n, isNumber, stopped
}

// Verbs returns all placeholders in format in source order.
func Verbs(format string) []Verb {
	var out []Verb
	for _, found := range percents(format) {
		if found.placeholder {
			out = append(out, Verb{Arg: found.arg, Verb: found.spec})
		}
	}
	return out
}

// Takes returns the highest 1-based argument index referenced by format, or 0 if none.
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

// rewritten replaces each '%' sequence in format using each.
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

// Agree reports whether translation uses valid placeholders matching english.
// Non-other plural forms may omit placeholders, and literal '%' signs may differ across languages.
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

// verbSet returns the distinct normalized placeholders in format.
func verbSet(format string) map[Verb]bool {
	out := map[Verb]bool{}
	for _, verb := range Verbs(format) {
		out[verb] = true
	}
	return out
}

// Named returns the populated plural forms of e in CLDR order.
func (e Entry) Named() []plural.Form {
	var forms []plural.Form
	for _, named := range formNames {
		if _, ok := e.Forms[named.form]; ok {
			forms = append(forms, named.form)
		}
	}
	return slices.Clip(forms)
}
