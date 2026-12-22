// Package lang handles localization for icebath using English-keyed message catalogs, CLDR plural and formatting rules.
// Active languages are passed via context.Context rather than global state.
//
// The server says its own words with it. A client program says its own words with the same package: it fills a Catalog from the
// entries LanguageService.Catalog returns for the language LanguageService.Pick chose (an entry's plural forms are keyed by the names
// FormOf reads), builds the Language with New, and formats numbers, sizes, durations, dates, lists and plurals in it.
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

// Language bundles locale metadata and translation catalog layers in precedence order.
type Language struct {
	known  Known
	tag    language.Tag
	layers []Catalog
	// Parameterized keys indexed by leading token for matching interpolated registry copy.
	templates map[string][]string
	// Memoized Copy results to avoid repeated template matching.
	copies   sync.Map
	copySize int
	copyMu   sync.Mutex
}

// English is the default source language with no translation catalog, made on first use.
var English = sync.OnceValue(func() *Language { return New(Known{ID: "en", Endonym: "English", English: "English"}) })

// New creates a Language from known and catalog layers ordered from highest to lowest priority, falling back to English.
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

// ID returns the canonical language identifier (for example, "de" or "zh-hant").
func (l *Language) ID() string { return l.known.ID }

// Endonym returns the language's name in its own script.
func (l *Language) Endonym() string { return l.known.Endonym }

// EnglishName returns the language's English name.
func (l *Language) EnglishName() string { return l.known.English }

// Known returns the language's metadata.
func (l *Language) Known() Known { return l.known }

// Tag returns the BCP 47 language.Tag for l.
func (l *Language) Tag() language.Tag { return l.tag }

// RightToLeft reports whether the language is written right-to-left. It is for a client program, which lays its text out in that
// direction.
func (l *Language) RightToLeft() bool { return l.known.RTL }

// entry looks up key across catalog layers in priority order.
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

// Has reports whether any catalog layer defines an entry for key.
func (l *Language) Has(key string) bool {
	_, ok := l.entry(key)
	return ok
}

// Say renders t in l.
func (l *Language) Say(t Text) string { return t.in(l) }

// T formats a message immediately in l.
func (l *Language) T(english string, args ...any) string { return T(english, args...).in(l) }

// N formats a pluralized message immediately in l.
func (l *Language) N(count any, one, other string, args ...any) string {
	return N(count, one, other, args...).in(l)
}

// As formats a context-disambiguated message immediately in l.
func (l *Language) As(context, english string, args ...any) string {
	return As(context, english, args...).in(l)
}

// Error translates every *lang.Error in err's unwrap chain while preserving non-localized error text.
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

// Copy translates registry copy by structural name, exact English key, or wildcard/template interpolation, falling back to english.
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

// layerText returns the singular translation text for key from the highest-priority layer.
func (l *Language) layerText(key string) string {
	entry, _ := l.entry(key)
	return entry.Text
}

// wildcard finds a catalog entry whose '*' ID segments match name.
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

// template finds the best matching parameterized catalog key for english and extracts its placeholder arguments.
func (l *Language) template(english string) (string, []any, bool) {
	candidates := slices.Concat(l.templates[firstWord(english)], l.templates[""])
	best, bestArgs, bestWords := "", []any(nil), -1
	for _, key := range candidates {
		args, ok := l.match(key, english)
		if !ok {
			continue
		}
		// Prefer templates with more literal characters over broader wildcard matches.
		if words := len(key) - 2*len(Verbs(key)); words > bestWords {
			best, bestArgs, bestWords = key, args, words
		}
	}
	return best, bestArgs, bestWords >= 0
}

// match extracts placeholder arguments from english against template.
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

// compiled caches compiled regexes for English template keys across languages.
var compiled sync.Map

// patternOf builds an anchored regex from template, turning placeholders into non-greedy captures.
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

// stringly rewrites every placeholder in format to an indexed %[n]s for substituting extracted template strings.
func stringly(format string) string {
	return rewritten(format, func(found percent) string {
		if !found.placeholder {
			return format[found.start:found.end]
		}
		return "%[" + strconv.Itoa(found.arg) + "]s"
	})
}

// firstWord returns the leading literal token before whitespace or '%', or "" if text starts with one.
func firstWord(text string) string {
	end := strings.IndexFunc(text, func(r rune) bool { return r == '%' || unicode.IsSpace(r) })
	if end < 0 {
		return text
	}
	return text[:end]
}

// Upper converts text to uppercase using l's locale casing rules (such as dotted I in Turkish).
func (l *Language) Upper(text string) string {
	if l.known.ID == "en" || text == "" {
		return strings.ToUpper(text)
	}
	return cases.Upper(l.tag).String(text)
}

// Capital uppercases only the first rune of text using l's locale casing rules. It is for a client program, which starts a sentence it
// builds from parts in the person's language.
func (l *Language) Capital(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	if first == utf8.RuneError {
		return text
	}
	return l.Upper(string(first)) + text[size:]
}

type spoken struct{}

// With returns a child context associated with l.
func With(ctx context.Context, l *Language) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, spoken{}, l)
}

// Of returns the Language attached to ctx, defaulting to English.
func Of(ctx context.Context) *Language {
	if l, ok := Spoken(ctx); ok {
		return l
	}
	return English()
}

// Spoken returns the Language attached to ctx, or false if none is set.
func Spoken(ctx context.Context) (*Language, bool) {
	if ctx == nil {
		return nil, false
	}
	l, ok := ctx.Value(spoken{}).(*Language)
	return l, ok && l != nil
}
