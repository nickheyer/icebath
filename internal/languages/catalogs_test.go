package languages

import (
	"maps"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/languages/internal/guard"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Every text a host message says anywhere, and every registry copy in a whole folder, is in its domain file in each of the sixteen
// languages. Fails naming each language and file with the YAML lines that fix it. It also fails naming the file and line for a message
// with English that is not constant, for a message function or a language's method passed as a value, and for a message in a folder
// without a domain in the host's domains file
func TestEveryTextIsInEveryLanguage(t *testing.T) {
	tr := readTree(t)
	for _, loose := range tr.Loose {
		t.Error(loose.String())
	}
	for _, missing := range guard.Missing(tr.Texts, map[string]guard.Files{guard.Host: readCatalogs(t)}) {
		t.Error(missing)
	}
}

// Every key in every host domain file is a text a folder in that domain says, registry copy in the tree, or a structural name. Fails
// naming each key the tree no longer says
func TestCatalogsHoldOnlyWhatIsSaid(t *testing.T) {
	tr := readTree(t)
	for _, unsaid := range guard.Unsaid(tr.Texts, guard.Host, readCatalogs(t), structural) {
		t.Error(unsaid)
	}
}

// Every translation takes the same arguments and verbs as its English. Fails naming the entry and the difference
func TestTranslationsKeepTheirPlaceholders(t *testing.T) {
	files := readCatalogs(t)
	for _, id := range slices.Sorted(maps.Keys(files)) {
		for _, name := range slices.Sorted(maps.Keys(files[id])) {
			for _, key := range slices.Sorted(maps.Keys(files[id][name])) {
				if why, ok := agrees(key, files[id][name][key]); !ok {
					t.Errorf("%s/%s/%s.yaml: %s", guard.Host, id, name, why.String())
				}
			}
		}
	}
}

// Every plural entry in a language has exactly the forms its CLDR rules use for whole numbers. Fails naming the entry, its forms and the
// forms the language needs
func TestPluralFormsOfEachLanguage(t *testing.T) {
	for _, unformed := range guard.Unformed(guard.Host, readCatalogs(t)) {
		t.Error(unformed)
	}
}

// Every form of every plural entry in the sixteen languages says its own words and nothing else. Fails naming the language, the file,
// the entry, the form and the words it said
func TestEveryFormOfAPluralSaysOnlyItsWords(t *testing.T) {
	for _, misformed := range guard.Misformed(guard.Host, readCatalogs(t), (*lang.Language).N) {
		t.Error(misformed)
	}
}

// The host's catalogs are the sixteen languages, each with the same domain files, and every file parses. A key in two files for a language
// has the same words in both. No English, form or context in a key or at a call site has a character from the key marks (lang.Marked).
// Fails naming each difference
func TestCatalogFilesAreWhole(t *testing.T) {
	tr := readTree(t)
	files, problems := hostFiles()
	for _, problem := range problems {
		t.Error(problem)
	}
	for _, whole := range guard.Whole(tr.Texts, map[string]guard.Files{guard.Host: files}) {
		t.Error(whole)
	}
}

// With no frontend registered, the host carries its catalogs for every one of the sixteen languages with no problem in them, and says
// every text in them in each language. A registry with no frontend speaks each language and keeps a pack from replacing each host text.
// Fails naming the language and the text
func TestTheHostSpeaksWithNoFrontend(t *testing.T) {
	for _, problem := range bundle().problems {
		t.Errorf("%s: %s", problem.Where.String(), problem.Text.String())
	}
	files := readCatalogs(t)
	var alone Registry
	for _, id := range guard.Carried() {
		if !Carries(id) || !alone.Speaks(id) {
			t.Errorf("with no frontend, the host lacks catalogs for %s", id)
		}
		spoken := Carried(id)
		for _, name := range slices.Sorted(maps.Keys(files[id])) {
			for _, key := range slices.Sorted(maps.Keys(files[id][name])) {
				if !spoken.Has(key) {
					t.Errorf("with no frontend, the host lacks words in %s for %q from %s.yaml", id, key, name)
				}
				if !alone.Replaces(id, key) {
					t.Errorf("a pack may replace the host's words in %s for %q from %s.yaml", id, key, name)
				}
			}
		}
	}
}
