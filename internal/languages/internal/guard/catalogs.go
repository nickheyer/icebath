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
	"sync"

	"golang.org/x/text/feature/plural"

	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Files maps a language ID and domain name (without .yaml) to its parsed catalog.
type Files map[string]map[string]lang.Catalog

// LoadCatalogs loads all YAML catalogs under root/catalogs and returns any read or parse errors.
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

// Carried returns the IDs of all non-English languages bundled with icebath.
func Carried() []string {
	var ids []string
	for _, known := range lang.Bundled() {
		if known.ID != "en" {
			ids = append(ids, known.ID)
		}
	}
	return ids
}

// fileFor returns the relative catalog file path for text in the given language.
func fileFor(text Said, id string) string {
	return text.Domain.Catalogs + "/" + id + "/" + text.Domain.Domain + ".yaml"
}

// Missing reports texts found in the Go tree that are missing from any bundled language catalog.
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
			out = append(out, fmt.Sprintf("%s is missing %d texts to add and translate:\n%s", at, len(keys), untranslated(keys, id)))
		}
	}
	return out
}

// untranslated formats missing keys as empty YAML catalog entries for the language.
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

// Unsaid reports catalog keys that are no longer referenced by code, registry text, or structural names.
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
					out = append(out, fmt.Sprintf("%s/%s/%s.yaml has unused key %q in domain %s", catalogs, id, name, key, name))
				}
			}
		}
	}
	return out
}

// Unformed reports plural catalog entries whose forms do not match the language's required CLDR integer forms.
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
					out = append(out, fmt.Sprintf("%s/%s/%s.yaml: %q has forms [%s], expected [%s] for %s", catalogs, id, name, key,
						formNames(has), formNames(needed), id))
				}
			}
		}
	}
	return out
}

// Misformed reports plural forms that produce fmt error markers (%!) when formatted with sample arguments.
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
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml: %q defines form %q, which is unused in %s", catalogs, id, name, key,
							lang.FormName(form), id))
						continue
					}
					if said := n(l, count, one, other, args...); strings.Contains(said, "%!") {
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml: form %s of %q formatted as %q for count %v", catalogs, id, name,
							lang.FormName(form), key, said, count))
					}
				}
			}
		}
	}
	return out
}

// countOf returns a representative integer or decimal count that selects form under the language's CLDR rules.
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
	// Test fractional counts with explicit CLDR operands (integer part, visible digit count, fraction digits).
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

// starred matches explicit argument-indexed width/precision verbs such as %*[1]d.
var starred = lazyRegexp(`\*\[([0-9]+)\]`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// standIns builds dummy format arguments matching the types expected by format's verbs.
func standIns(format string) []any {
	args := make([]any, lang.Takes(format))
	for i := range args {
		args[i] = "x"
	}
	stars := starred()
	for _, verb := range lang.Verbs(format) {
		// Argument-indexed width and precision flags require an integer.
		for _, star := range stars.FindAllStringSubmatch(verb.Verb, -1) {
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

// formNames joins plural form names into a comma-separated string.
func formNames(forms []plural.Form) string {
	var names []string
	for _, form := range forms {
		names = append(names, lang.FormName(form))
	}
	return strings.Join(names, ", ")
}

// Whole verifies that all speakers have the 16 required languages, identical domain files,
// consistent translations per language, and no lang.Marked separator characters.
func Whole(texts []Said, catalogs map[string]Files) []string {
	var out []string
	want := slices.Sorted(slices.Values(Carried()))
	seen := map[string]map[string]lang.Entry{}
	for _, speaker := range slices.Sorted(maps.Keys(catalogs)) {
		files := catalogs[speaker]
		if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, want) {
			out = append(out, fmt.Sprintf("%s has languages %v, expected %v", speaker, got, want))
		}
		var names []string
		if ids := slices.Sorted(maps.Keys(files)); len(ids) > 0 {
			names = slices.Sorted(maps.Keys(files[ids[0]]))
		}
		for _, id := range slices.Sorted(maps.Keys(files)) {
			if got := slices.Sorted(maps.Keys(files[id])); !slices.Equal(got, names) {
				out = append(out, fmt.Sprintf("%s/%s has domain files %v, expected %v", speaker, id, got, names))
			}
			if seen[id] == nil {
				seen[id] = map[string]lang.Entry{}
			}
			for _, name := range slices.Sorted(maps.Keys(files[id])) {
				for _, key := range slices.Sorted(maps.Keys(files[id][name])) {
					entry := files[id][name][key]
					if before, ok := seen[id][key]; ok && !same(before, entry) {
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml has conflicting translation for %q", speaker, id, name, key))
					}
					seen[id][key] = entry
					if english, one, context, _ := lang.Parts(key); lang.Marked(english) || lang.Marked(one) || lang.Marked(context) {
						out = append(out, fmt.Sprintf("%s/%s/%s.yaml: key %q contains a reserved lang.Marked character", speaker, id, name, key))
					}
				}
			}
		}
	}
	for _, text := range texts {
		if text.Marked {
			out = append(out, fmt.Sprintf("%s: key %q contains a reserved lang.Marked character", text.At, text.Key))
		}
	}
	return out
}

// same reports whether two catalog entries have identical text and plural forms.
func same(a, b lang.Entry) bool {
	return a.Text == b.Text && maps.Equal(a.Forms, b.Forms)
}
