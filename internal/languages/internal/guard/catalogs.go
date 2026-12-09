package guard

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/feature/plural"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// A speaker's catalogs file by file: by language id, then by domain file name without .yaml, the catalog
type Files map[string]map[string]lang.Catalog

// Loads a speaker's catalogs below the root file by file. It also returns the files that do not parse, each with its place and the reason
func LoadCatalogs(root, catalogs string) (Files, []string) {
	out := Files{}
	var problems []string
	dir := filepath.Join(root, filepath.FromSlash(catalogs))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out, []string{err.Error()}
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		out[entry.Name()] = map[string]lang.Catalog{}
		names, _ := os.ReadDir(filepath.Join(dir, entry.Name()))
		for _, name := range names {
			at := catalogs + "/" + entry.Name() + "/" + name.Name()
			data, err := os.ReadFile(filepath.Join(dir, entry.Name(), name.Name()))
			if err != nil {
				problems = append(problems, at+": "+err.Error())
				continue
			}
			catalog, err := lang.Parse(data)
			if err != nil {
				problems = append(problems, at+": "+err.Error())
				continue
			}
			out[entry.Name()][strings.TrimSuffix(name.Name(), ".yaml")] = catalog
		}
	}
	return out, problems
}

// Ids for the sixteen languages icebath carries catalogs for
func Carried() []string {
	var ids []string
	for _, known := range lang.Bundled() {
		if known.ID != "en" {
			ids = append(ids, known.ID)
		}
	}
	return ids
}

// The domain file a text belongs in for a language, below the root
func fileFor(text Said, id string) string {
	return text.Domain.Catalogs + "/" + id + "/" + text.Domain.Domain + ".yaml"
}

// Reports each domain file that lacks texts the tree says, for every carried language, with the YAML lines that add them. The catalogs
// map has each speaker's files by its catalogs folder
func Missing(texts []Said, catalogs map[string]Files) []string {
	var out []string
	for _, id := range Carried() {
		missing := map[string][]string{}
		for _, text := range texts {
			if _, ok := catalogs[text.Domain.Catalogs][id][text.Domain.Domain][text.Key]; ok {
				continue
			}
			if at := fileFor(text, id); !slices.Contains(missing[at], text.Key) {
				missing[at] = append(missing[at], text.Key)
			}
		}
		for _, at := range slices.Sorted(maps.Keys(missing)) {
			keys := missing[at]
			slices.Sort(keys)
			out = append(out, fmt.Sprintf("%s lacks %d texts, to add and translate:\n%s", at, len(keys), untranslated(keys, id)))
		}
	}
	return out
}

// YAML lines that add the keys with empty words, with the forms a plural needs in the language
func untranslated(keys []string, id string) string {
	var lines strings.Builder
	for _, key := range keys {
		lines.WriteString(strconv.Quote(key))
		if _, _, _, isPlural := lang.Parts(key); isPlural {
			lines.WriteString(":\n")
			for _, form := range lang.Needed(id) {
				lines.WriteString("  " + lang.FormName(form) + ": \"\"\n")
			}
			continue
		}
		lines.WriteString(": \"\"\n")
	}
	return lines.String()
}

// Reports each key in a speaker's files that the tree no longer says: no folder in its domain says it, it is not registry copy anywhere
// in the tree, and structural reports it is not a structural name
func Unsaid(texts []Said, catalogs string, files Files, structural func(key string) bool) []string {
	saidIn := map[string]map[string]bool{}
	copies := map[string]bool{}
	for _, text := range texts {
		if text.Copy {
			copies[text.Key] = true
		}
		if text.Domain.Catalogs != catalogs {
			continue
		}
		if saidIn[text.Domain.Domain] == nil {
			saidIn[text.Domain.Domain] = map[string]bool{}
		}
		saidIn[text.Domain.Domain][text.Key] = true
	}
	var out []string
	for _, id := range slices.Sorted(maps.Keys(files)) {
		for _, name := range slices.Sorted(maps.Keys(files[id])) {
			for _, key := range slices.Sorted(maps.Keys(files[id][name])) {
				if !saidIn[name][key] && !copies[key] && !structural(key) {
					out = append(out, fmt.Sprintf("%s/%s/%s.yaml has %q, and no folder in the %s domain says it now", catalogs, id, name, key,
						name))
				}
			}
		}
	}
	return out
}

// Reports each plural entry in a speaker's files with forms other than exactly the forms its language's CLDR rules use for whole numbers
func Unformed(catalogs string, files Files) []string {
	var out []string
	for _, id := range slices.Sorted(maps.Keys(files)) {
		needed := lang.Needed(id)
		for _, name := range slices.Sorted(maps.Keys(files[id])) {
			for _, key := range slices.Sorted(maps.Keys(files[id][name])) {
				entry := files[id][name][key]
				if !entry.Plural() {
					continue
				}
				if has := entry.Named(); !slices.Equal(has, needed) {
					out = append(out, fmt.Sprintf("%s/%s/%s.yaml: %q has the forms %s, and %s needs %s", catalogs, id, name, key,
						formNames(has), id, formNames(needed)))
				}
			}
		}
	}
	return out
}

// Reports each form of a plural entry in a speaker's files that says more than its own words. The check says every form for a count its
// language gives that form, a whole count where one exists and otherwise a fraction, with arguments matching the kinds the format verbs in
// its English take. A form must then have none of fmt's marks for an extra argument, a missing argument or an argument with the wrong
// kind, a form that leaves the count out included. The function n says a plural in a language, and a test gives (*lang.Language).N
func Misformed(catalogs string, files Files, n func(l *lang.Language, count any, one, other string, args ...any) string) []string {
	var out []string
	for _, id := range slices.Sorted(maps.Keys(files)) {
		known, ok := lang.Describe(id)
		if !ok {
			out = append(out, fmt.Sprintf("%s/%s is not a known language", catalogs, id))
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(files[id])) {
			catalog := files[id][name]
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
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml: %q has the form %s, and no count takes it in %s", catalogs, id, name, key,
							lang.FormName(form), id))
						continue
					}
					if said := n(l, count, one, other, args...); strings.Contains(said, "%!") {
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml: the %s form for %q says %q for %v", catalogs, id, name,
							lang.FormName(form), key, said, count))
					}
				}
			}
		}
	}
	return out
}

// A count the language's CLDR rules give the form: the smallest whole count up to a thousand, or one of three past a million, otherwise
// a fraction, since the form other in Russian and Ukrainian is the form for a count with a fraction, which a length of time passes to N
// (1.5 seconds). False for a form no count takes. lang.Needed gives the same forms, so this covers every form a catalog needs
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
	// Each fraction with the operands the rules read: the whole part, the count of fraction digits, and the fraction digits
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

// The argument a format verb reads its width or its precision from, written the way lang.Verbs writes it
var starred = regexp.MustCompile(`\*\[([0-9]+)\]`)

// Arguments for a format, one for each it takes, each matching the kind its format verb formats: a whole number, a fraction, a switch, an
// error, or words for any other kind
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

// The form names, joined
func formNames(forms []plural.Form) string {
	var names []string
	for _, form := range forms {
		names = append(names, lang.FormName(form))
	}
	return strings.Join(names, ", ")
}

// Reports what keeps the speakers' files from being whole. Each speaker has exactly the sixteen carried languages, each language with the
// same domain files. A key in two files for one language, in one speaker or in two, has the same words in both. No English, form or
// context in a key or at a call site has a character from the key marks (lang.Marked). The catalogs map has each speaker's files by its
// catalogs folder
func Whole(texts []Said, catalogs map[string]Files) []string {
	var out []string
	want := slices.Sorted(slices.Values(Carried()))
	seen := map[string]map[string]lang.Entry{}
	for _, speaker := range slices.Sorted(maps.Keys(catalogs)) {
		files := catalogs[speaker]
		if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, want) {
			out = append(out, fmt.Sprintf("%s has the languages %v, and icebath carries catalogs for %v", speaker, got, want))
		}
		var names []string
		if ids := slices.Sorted(maps.Keys(files)); len(ids) > 0 {
			names = slices.Sorted(maps.Keys(files[ids[0]]))
		}
		for _, id := range slices.Sorted(maps.Keys(files)) {
			if got := slices.Sorted(maps.Keys(files[id])); !slices.Equal(got, names) {
				out = append(out, fmt.Sprintf("%s/%s has the files %v, and the other languages have %v", speaker, id, got, names))
			}
			if seen[id] == nil {
				seen[id] = map[string]lang.Entry{}
			}
			for _, name := range slices.Sorted(maps.Keys(files[id])) {
				for _, key := range slices.Sorted(maps.Keys(files[id][name])) {
					entry := files[id][name][key]
					if before, ok := seen[id][key]; ok && !same(before, entry) {
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml gives %q other words than another file for the language", speaker, id,
							name, key))
					}
					seen[id][key] = entry
					if english, one, context, _ := lang.Parts(key); lang.Marked(english) || lang.Marked(one) || lang.Marked(context) {
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml: the English for %q has a key mark", speaker, id, name, key))
					}
				}
			}
		}
	}
	for _, text := range texts {
		if text.Marked {
			out = append(out, fmt.Sprintf("%s: the English for %q has a key mark", text.At, text.Key))
		}
	}
	return out
}

// Whether two entries have the same words
func same(a, b lang.Entry) bool {
	return a.Text == b.Text && maps.Equal(a.Forms, b.Forms)
}
