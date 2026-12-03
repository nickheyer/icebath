// Package lang says icebath's texts in a person's language: messages named by their English and said where they reach the person, the
// catalogs that hold a language's words for them, the plural rules, number, date and list forms of each language, and which way it is
// written. It keeps no language of its own: each request, window and chat app carries the one it speaks in its context
package lang

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// A language as a request, a window or a chat app speaks it: what it is, and its catalogs in the order their words win
type Language struct {
	known  Known
	tag    language.Tag
	layers []Catalog
	// Keys of the layers that hold a placeholder, by the first word they start with, which copy made from data is matched against
	templates map[string][]string
	// What Copy said of each text, kept since registry copy is said again and again
	copies   sync.Map
	copySize int
	copyMu   sync.Mutex
}

// English as the sites write it, with no catalog
var English = New(Known{ID: "en", Endonym: "English", English: "English"})

// The language with its catalogs, the first layer's words winning; what no layer holds is said in the English of its site
func New(known Known, layers ...Catalog) *Language {
	l := &Language{known: known, tag: tagOf(known.ID), layers: layers, templates: map[string][]string{}}
	for _, layer := range layers {
		for key, entry := range layer {
			if _, _, context, plural := Parts(key); entry.Plural() || plural || context != "" || len(Verbs(key)) == 0 {
				continue
			}
			first := firstWord(key)
			l.templates[first] = append(l.templates[first], key)
		}
	}
	return l
}

// Id of the language, such as de or zh-hant
func (l *Language) ID() string { return l.known.ID }

// What the language calls itself
func (l *Language) Endonym() string { return l.known.Endonym }

// What English calls the language
func (l *Language) EnglishName() string { return l.known.English }

// The language as a person picks it
func (l *Language) Known() Known { return l.known }

// Tag of the language for the language data of the program
func (l *Language) Tag() language.Tag { return l.tag }

// Whether the language is written right to left
func (l *Language) RightToLeft() bool { return l.known.RTL }

// Words a layer of the language holds under the key
func (l *Language) entry(key string) (Entry, bool) {
	if key == "" {
		return Entry{}, false
	}
	for _, layer := range l.layers {
		if entry, ok := layer[key]; ok {
			return entry, true
		}
	}
	return Entry{}, false
}

// Whether a layer of the language holds words under the key
func (l *Language) Has(key string) bool {
	_, ok := l.entry(key)
	return ok
}

// The text in the language
func (l *Language) Say(t Text) string { return t.in(l) }

// A message said in the language at once, for a text made for the person who asked
func (l *Language) T(english string, args ...any) string { return T(english, args...).in(l) }

// A message whose words follow a count, said in the language at once
func (l *Language) N(count any, one, other string, args ...any) string {
	return N(count, one, other, args...).in(l)
}

// A message whose English is said two ways, said in the language at once
func (l *Language) As(context, english string, args ...any) string {
	return As(context, english, args...).in(l)
}

// The error as a person reads it in the language: every message of its chain said in it, what is no message as it is written
func (l *Language) Error(err error) string {
	if err == nil {
		return ""
	}
	if message, ok := err.(*Error); ok {
		return message.text.in(l)
	}
	text := err.Error()
	chain(err, func(inner error) {
		if message, ok := inner.(*Error); ok {
			if english, said := message.Error(), message.text.in(l); said != english {
				text = strings.Replace(text, english, said, 1)
			}
		}
	})
	return text
}

// Registry copy in the language, such as the title of a setting: the words of its structural name where a layer has them, then those
// of its English, then, for copy made from data, the words of the template its English was made from with the data in its holes (a
// structural name with * for the data's part saying it differently there), else the English
func (l *Language) Copy(name, english string) string {
	if english == "" || len(l.layers) == 0 {
		return english
	}
	asked := name + "\x00" + english
	if said, ok := l.copies.Load(asked); ok {
		return said.(string)
	}
	said := l.copy(name, english)
	l.copyMu.Lock()
	if l.copySize >= 1<<16 {
		l.copies.Clear()
		l.copySize = 0
	}
	l.copySize++
	l.copyMu.Unlock()
	l.copies.Store(asked, said)
	return said
}

func (l *Language) copy(name, english string) string {
	if entry, ok := l.entry(name); ok && !entry.Plural() {
		return entry.Text
	}
	if entry, ok := l.entry(english); ok && !entry.Plural() {
		return entry.Text
	}
	template, args, ok := l.template(english)
	if !ok {
		return english
	}
	words := l.layerText(template)
	if wild, ok := l.wildcard(name); ok {
		words = wild
	}
	return formatted(stringly(words), args)
}

// Words of the key in the first layer that holds them
func (l *Language) layerText(key string) string {
	entry, _ := l.entry(key)
	return entry.Text
}

// Words of a structural name with * in place of parts of its id that match the name, false when no layer holds one
func (l *Language) wildcard(name string) (string, bool) {
	kind, rest, ok := strings.Cut(name, ":")
	if !ok {
		return "", false
	}
	cut := strings.LastIndexByte(rest, ':')
	if cut < 0 {
		return "", false
	}
	id, field := strings.Split(rest[:cut], "."), rest[cut+1:]
	for _, layer := range l.layers {
		for key, entry := range layer {
			if entry.Plural() || !strings.HasPrefix(key, kind+":") || !strings.HasSuffix(key, ":"+field) || !strings.Contains(key, "*") {
				continue
			}
			parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(key, kind+":"), ":"+field), ".")
			if len(parts) != len(id) {
				continue
			}
			matched := true
			for i, part := range parts {
				if part != "*" && part != id[i] {
					matched = false
					break
				}
			}
			if matched {
				return entry.Text, true
			}
		}
	}
	return "", false
}

// Template of the layers the English was made from, and the parts of the English in its holes, by the order the holes take them
func (l *Language) template(english string) (string, []any, bool) {
	candidates := slices.Concat(l.templates[firstWord(english)], l.templates[""])
	best, bestArgs, bestWords := "", []any(nil), -1
	for _, key := range candidates {
		args, ok := l.match(key, english)
		if !ok {
			continue
		}
		// The template with the most of its own words wins over one whose holes took more of the English
		if words := len(key) - 2*len(Verbs(key)); words > bestWords {
			best, bestArgs, bestWords = key, args, words
		}
	}
	return best, bestArgs, bestWords >= 0
}

// Parts of the English in the holes of the template, by the arguments the holes take, false when the template does not make it
func (l *Language) match(template, english string) ([]any, bool) {
	var pattern *regexp.Regexp
	if made, ok := compiled.Load(template); ok {
		pattern = made.(*regexp.Regexp)
	} else {
		pattern = regexp.MustCompile(patternOf(template))
		compiled.Store(template, pattern)
	}
	found := pattern.FindStringSubmatch(english)
	if found == nil {
		return nil, false
	}
	verbs := Verbs(template)
	most := 0
	for _, verb := range verbs {
		most = max(most, verb.Arg)
	}
	args := make([]any, most)
	for i, verb := range verbs {
		args[verb.Arg-1] = found[i+1]
	}
	for i := range args {
		if args[i] == nil {
			args[i] = ""
		}
	}
	return args, formatted(stringly(template), args) == english
}

// Compiled patterns of the templates, one map for every language since a template is the same English in each
var compiled sync.Map

// Regular expression of a template: its words as they are, each placeholder any text, a doubled percent sign the one its site's format
// made of it
func patternOf(template string) string {
	var b strings.Builder
	b.WriteString("^")
	at := 0
	for _, found := range percents(template) {
		b.WriteString(regexp.QuoteMeta(template[at:found.start]))
		switch {
		case found.placeholder:
			b.WriteString("(.+?)")
		default:
			b.WriteString("%")
		}
		at = found.end
	}
	b.WriteString(regexp.QuoteMeta(template[at:]))
	b.WriteString("$")
	return b.String()
}

// Format with every placeholder written as %s naming the argument it takes, so words filled with the parts of an English fill their
// placeholders and nothing else, whatever verb, width or precision the format of the site gave them
func stringly(format string) string {
	return rewritten(format, func(found percent) string {
		if !found.placeholder {
			return format[found.start:found.end]
		}
		return "%[" + strconv.Itoa(found.arg) + "]s"
	})
}

// First word of a text, up to a space or a hole; empty for a text that starts with a hole
func firstWord(text string) string {
	end := strings.IndexFunc(text, func(r rune) bool { return r == '%' || unicode.IsSpace(r) })
	if end < 0 {
		return text
	}
	return text[:end]
}

// The text in capitals by the casing of the language, such as Turkish keeping the dot of its i
func (l *Language) Upper(text string) string {
	if l.known.ID == "en" || text == "" {
		return strings.ToUpper(text)
	}
	return cases.Upper(l.tag).String(text)
}

// The text with its first letter in capitals by the casing of the language
func (l *Language) Capital(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	if first == utf8.RuneError {
		return text
	}
	return l.Upper(string(first)) + text[size:]
}

type spoken struct{}

// The context carrying the language its work speaks to a person in
func With(ctx context.Context, l *Language) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, spoken{}, l)
}

// Language the work of the context speaks to a person in, English when it carries none
func Of(ctx context.Context) *Language {
	if l, ok := Spoken(ctx); ok {
		return l
	}
	return English
}

// Language the context carries, false when it carries none, such as the work of a scheduled job no person asked for
func Spoken(ctx context.Context) (*Language, bool) {
	if ctx == nil {
		return nil, false
	}
	l, ok := ctx.Value(spoken{}).(*Language)
	return l, ok && l != nil
}
