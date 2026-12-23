package languages

import (
	"maps"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/languages/internal/guard"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Verify every localized call and whole-folder registry text exists in all 16 language catalogs,
// and flag non-constant English strings, function-value calls, and unmapped folders.
func TestEveryTextIsInEveryLanguage(t *testing.T) {
	tr := readTree(t)
	for _, loose := range tr.Loose {
		t.Error(loose.String())
	}
	for _, missing := range guard.Missing(tr.Texts, map[string]guard.Files{guard.Host: readCatalogs(t)}) {
		t.Error(missing)
	}
}

// Verify every key in host domain catalogs is used by that domain, registry text, or a structural name.
func TestCatalogsHoldOnlyWhatIsSaid(t *testing.T) {
	tr := readTree(t)
	for _, unsaid := range guard.Unsaid(tr.Texts, guard.Host, readCatalogs(t), structural) {
		t.Error(unsaid)
	}
}

// Verify every translation uses the same format arguments and verbs as the English source.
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

// Verify every plural entry has the exact CLDR plural forms required for integers in that language.
func TestPluralFormsOfEachLanguage(t *testing.T) {
	for _, unformed := range guard.Unformed(guard.Host, readCatalogs(t)) {
		t.Error(unformed)
	}
}

// Verify every plural form formats without extra or mismatched fmt placeholders.
func TestEveryFormOfAPluralSaysOnlyItsWords(t *testing.T) {
	for _, misformed := range guard.Misformed(guard.Host, readCatalogs(t), (*lang.Language).N) {
		t.Error(misformed)
	}
}

// Verify all 16 host catalogs share the same domain files, parse cleanly, have consistent values
// across files, and contain no lang.Marked separator characters.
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

// Verify the host loads all 16 bundled language catalogs with no program's catalogs carried and
// prevents extension packs from overriding host strings.
func TestTheHostSpeaksWithNothingCarried(t *testing.T) {
	for _, problem := range bundle().problems {
		t.Errorf("%s: %s", problem.Where.String(), problem.Text.String())
	}
	files := readCatalogs(t)
	var alone Registry
	for _, id := range guard.Carried() {
		if !Carries(id) || !alone.Speaks(id) {
			t.Errorf("host missing catalog for %s with nothing carried", id)
		}
		spoken := Carried(id)
		for _, name := range slices.Sorted(maps.Keys(files[id])) {
			for _, key := range slices.Sorted(maps.Keys(files[id][name])) {
				if !spoken.Has(key) {
					t.Errorf("host missing translation in %s for %q (%s.yaml) with nothing carried", id, key, name)
				}
				if !alone.Replaces(id, key) {
					t.Errorf("extension pack allowed to override host string in %s for %q (%s.yaml)", id, key, name)
				}
			}
		}
	}
}
