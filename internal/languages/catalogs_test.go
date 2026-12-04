package languages

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/text/feature/plural"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Every Go file of the tree parses, so what the tree says can be read for the catalogs. Fails naming each file that does not, with where
// and why, or why the tree could not be read. The other tests of the catalogs skip meanwhile, so one broken file is one failure
func TestEveryGoFileParses(t *testing.T) {
	tr, err := read()
	if err != nil {
		t.Fatalf("the tree could not be read for the catalogs: %v", err)
	}
	for _, unread := range tr.unread {
		t.Errorf("%s: this file does not parse, so the catalogs can't be checked against it", unread)
	}
}

// The ids of the sixteen languages icebath carries catalogs for
func carried() []string {
	var ids []string
	for _, known := range lang.Bundled() {
		if known.ID != "en" {
			ids = append(ids, known.ID)
		}
	}
	return ids
}

// Every text a message says anywhere, and every registry copy of a whole folder, is in the domain file of its folder in each of the
// sixteen languages. Fails naming, per language and file, the YAML lines that put it right; and, with file and line, a message whose
// English is not constant, a message function or a language's method handed on as a value, and a message said in a folder domains.yaml
// names no domain for
func TestEveryTextIsInEveryLanguage(t *testing.T) {
	tr := readTree(t)
	for _, loose := range tr.loose {
		t.Error(loose.String())
	}
	catalogs := readCatalogs(t, tr.root)
	for _, id := range carried() {
		missing := map[string][]string{}
		for _, text := range tr.texts {
			if _, ok := catalogs[id][text.dir][text.key]; !ok && !slices.Contains(missing[text.dir], text.key) {
				missing[text.dir] = append(missing[text.dir], text.key)
			}
		}
		for _, domain := range slices.Sorted(maps.Keys(missing)) {
			keys := missing[domain]
			slices.Sort(keys)
			var lines strings.Builder
			for _, key := range keys {
				lines.WriteString(quoted(key))
				if _, plural := English(key); plural {
					lines.WriteString(":\n")
					for _, form := range lang.Needed(id) {
						lines.WriteString("  " + lang.FormName(form) + ": \"\"\n")
					}
					continue
				}
				lines.WriteString(": \"\"\n")
			}
			t.Errorf("%s/%s/%s.yaml lacks %d texts, to add and translate:\n%s", localesDir, id, domain, len(keys), lines.String())
		}
	}
}

// Every key of every domain file is a text a folder of that domain says, registry copy of the tree, or a structural name. Fails naming
// the keys that no longer name anything
func TestCatalogsHoldOnlyWhatIsSaid(t *testing.T) {
	tr := readTree(t)
	saidIn := map[string]map[string]bool{}
	copies := map[string]bool{}
	for _, text := range tr.texts {
		if saidIn[text.dir] == nil {
			saidIn[text.dir] = map[string]bool{}
		}
		saidIn[text.dir][text.key] = true
		if text.copy {
			copies[text.key] = true
		}
	}
	for id, byFile := range readCatalogs(t, tr.root) {
		for name, catalog := range byFile {
			for key := range catalog {
				if !saidIn[name][key] && !copies[key] && !structural(key) {
					t.Errorf("%s/%s/%s.yaml holds %q, which nothing in the folders of %s says any more", localesDir, id, name, key, name)
				}
			}
		}
	}
}

// Every translation takes the arguments and verbs of its English. Fails naming the entry and what differs
func TestTranslationsKeepTheirPlaceholders(t *testing.T) {
	tr := readTree(t)
	for id, byFile := range readCatalogs(t, tr.root) {
		for name, catalog := range byFile {
			for key, entry := range catalog {
				if why, ok := agrees(key, entry); !ok {
					t.Errorf("%s/%s/%s.yaml: %s", localesDir, id, name, why.String())
				}
			}
		}
	}
}

// Every plural entry of a language has the forms its CLDR rules use for whole numbers, and no other. Fails naming the entry, the forms
// it has and the forms the language needs
func TestPluralFormsOfEachLanguage(t *testing.T) {
	tr := readTree(t)
	for id, byFile := range readCatalogs(t, tr.root) {
		needed := lang.Needed(id)
		for name, catalog := range byFile {
			for key, entry := range catalog {
				if !entry.Plural() {
					continue
				}
				if has := entry.Named(); !slices.Equal(has, needed) {
					t.Errorf("%s/%s/%s.yaml: %q has the forms %s, and %s needs %s", localesDir, id, name, key, formNames(has), id,
						formNames(needed))
				}
			}
		}
	}
}

// Every form of every plural entry of the sixteen languages says its own words and nothing else: said for a count the language gives that
// form, whole where one takes it and otherwise a fraction, with arguments of the kinds the placeholders of its English take, it holds none
// of fmt's marks of an argument too many, too few or of the wrong kind, a form that leaves the count out included. Fails naming the
// language, the file, the entry, the form and what it said
func TestEveryFormOfAPluralSaysOnlyItsWords(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatalf("the root of the module can't be found: %v", err)
	}
	catalogs, problems := loadCatalogs(root)
	if len(problems) > 0 {
		t.Skipf("%d catalog files do not read; TestCatalogFilesAreWhole names them", len(problems))
	}
	for _, id := range slices.Sorted(maps.Keys(catalogs)) {
		known, ok := lang.Describe(id)
		if !ok {
			t.Errorf("%s/%s names no language", localesDir, id)
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(catalogs[id])) {
			catalog := catalogs[id][name]
			l := lang.New(known, catalog)
			for _, key := range slices.Sorted(maps.Keys(catalog)) {
				entry := catalog[key]
				if !entry.Plural() {
					continue
				}
				other, one, _, _ := lang.Parts(key)
				args := standIns(other)
				for _, form := range entry.Named() {
					count, ok := countOf(l, form)
					if !ok {
						t.Errorf("%s/%s/%s.yaml: %q has the form %s, which no count takes in %s", localesDir, id, name, key,
							lang.FormName(form), id)
						continue
					}
					if said := l.N(count, one, other, args...); strings.Contains(said, "%!") {
						t.Errorf("%s/%s/%s.yaml: the %s form of %q says %q for %v", localesDir, id, name, lang.FormName(form), key, said,
							count)
					}
				}
			}
		}
	}
}

// A count the CLDR rules of the language give the form: the smallest whole one up to a thousand or of three past a million, otherwise a
// fraction, as the form other of Russian and Ukrainian is the one of a count with a fraction, which a length of time hands N (1.5
// seconds). false for a form none of them takes. lang.Needed names the same forms, so every form a catalog must hold is said here
func countOf(l *lang.Language, form plural.Form) (any, bool) {
	counts := make([]int, 0, 1004)
	for n := range 1001 {
		counts = append(counts, n)
	}
	for _, n := range append(counts, 1_000_000, 2_000_000, 10_000_000-1) {
		if plural.Cardinal.MatchPlural(l.Tag(), n, 0, 0, 0, 0) == form {
			return n, true
		}
	}
	// Each fraction with the operands the rules read of it: the whole part, the count of fraction digits, the fraction digits
	for _, x := range []struct {
		value            float64
		whole, digits, f int
	}{{0.5, 0, 1, 5}, {1.5, 1, 1, 5}, {2.5, 2, 1, 5}, {5.5, 5, 1, 5}, {0.25, 0, 2, 25}} {
		if plural.Cardinal.MatchPlural(l.Tag(), x.whole, x.digits, x.digits, x.f, x.f) == form {
			return x.value, true
		}
	}
	return nil, false
}

// The argument a placeholder reads its width or its precision from, as lang.Verbs writes it
var starred = regexp.MustCompile(`\*\[([0-9]+)\]`)

// Arguments for a format, one for each it takes, of the kind its placeholder formats: a whole number, a fraction, a switch, an error, or
// words for any other
func standIns(format string) []any {
	args := make([]any, lang.Takes(format))
	for i := range args {
		args[i] = "x"
	}
	for _, verb := range lang.Verbs(format) {
		// A width or a precision read from an argument reads a whole number
		for _, star := range starred.FindAllStringSubmatch(verb.Verb, -1) {
			if n, err := strconv.Atoi(star[1]); err == nil && n >= 1 && n <= len(args) {
				args[n-1] = 7
			}
		}
		switch verb.Verb[len(verb.Verb)-1] {
		case 'd', 'x', 'X', 'o', 'O', 'b', 'c', 'U':
			args[verb.Arg-1] = 7
		case 'f', 'F', 'e', 'E', 'g', 'G':
			args[verb.Arg-1] = 1.5
		case 't':
			args[verb.Arg-1] = true
		case 'w':
			args[verb.Arg-1] = errors.New("x")
		}
	}
	return args
}

// Names of forms, joined
func formNames(forms []plural.Form) string {
	var names []string
	for _, form := range forms {
		names = append(names, lang.FormName(form))
	}
	return strings.Join(names, ", ")
}

// The bundled catalogs are the sixteen languages, each with the same domain files, every file parsing. A key in two files of a language
// has the same words in both. No English, form or context of a key or of a site holds a character the marks of a key are made of
// (lang.Marked). Fails naming what differs
func TestCatalogFilesAreWhole(t *testing.T) {
	tr := readTree(t)
	catalogs, problems := loadCatalogs(tr.root)
	for _, problem := range problems {
		t.Error(problem)
	}
	if got, want := slices.Sorted(maps.Keys(catalogs)), slices.Sorted(slices.Values(carried())); !slices.Equal(got, want) {
		t.Errorf("%s holds the languages %v, and icebath carries %v", localesDir, got, want)
	}
	var files []string
	for _, byFile := range catalogs {
		files = slices.Sorted(maps.Keys(byFile))
		break
	}
	for id, byFile := range catalogs {
		if names := slices.Sorted(maps.Keys(byFile)); !slices.Equal(names, files) {
			t.Errorf("%s/%s holds the files %v, and the other languages %v", localesDir, id, names, files)
		}
		seen := map[string]lang.Entry{}
		for _, name := range slices.Sorted(maps.Keys(byFile)) {
			for key, entry := range byFile[name] {
				if before, ok := seen[key]; ok && !same(before, entry) {
					t.Errorf("%s/%s: %q has other words in %s.yaml than in another file of the language", localesDir, id, key, name)
				}
				seen[key] = entry
				if english, one, context, _ := lang.Parts(key); lang.Marked(english) || lang.Marked(one) || lang.Marked(context) {
					t.Errorf("%s/%s/%s.yaml: %q holds a mark of a key in its English", localesDir, id, name, key)
				}
			}
		}
	}
	for _, text := range tr.texts {
		if text.marked {
			t.Errorf("%s: %q holds a mark of a key in its English", text.at, text.key)
		}
	}
}

// Whether two entries have the same words
func same(a, b lang.Entry) bool {
	return a.Text == b.Text && maps.Equal(a.Forms, b.Forms)
}

// In the folders domains.yaml marks whole, no sentence is handed to a person outside a message: no capitalized sentence goes to
// errors.New, fmt.Errorf, connect.NewError, a toast, a hub's Fail or Busy, wm.Notify, Tell or TellIn, or is returned by a slash command.
// Fails naming the file and the sentence
func TestNoTextLeftOutside(t *testing.T) {
	for _, outside := range readTree(t).outside {
		t.Error(outside.String())
	}
}

// Every call by the name of a message is told by the types of a build that builds its file: a message when it calls a message function
// of pkg/lang or pkg/ui/lang, a method of a language, or the method of an interface or type parameter a language satisfies, and no
// message when it calls anything else. Fails naming, with file and line, each call whose build could not type what it is called on, and
// each in a file no build of any platform, cgo setting and tags builds, with why
func TestEveryMessageCallIsTyped(t *testing.T) {
	for _, call := range readTree(t).untyped {
		t.Error(call.String())
	}
}
