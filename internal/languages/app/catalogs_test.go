package app

import (
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/languages/internal/guard"
	languagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1"
	base "github.com/nickheyer/icebath/v2/pkg/lang"
)

const (
	// Terminal UI catalog directory relative to the repository root.
	ownCatalogs = "internal/languages/app/locales"
	// Directory containing guard test fixtures for the terminal UI.
	ownProof = "internal/languages/app/testdata/guard"
)

// appFacts builds guard rules for the terminal UI on top of the host rules, adding pkg/ui/lang and Screen/Action copy fields.
func appFacts(domains ...[]guard.Domain) guard.Facts {
	fields := guard.HostCopy()
	fields[guard.Module+"/pkg/tui.Screen"] = []string{"Title", "Short", "Where"}
	fields[guard.Module+"/pkg/ui/keys.Action"] = []string{"Label", "Doc"}
	return guard.Facts{Libraries: []string{guard.Module + "/pkg/ui/lang"}, Copy: fields, Domains: slices.Concat(domains...)}
}

// speakers loads the host and terminal UI domain configurations once.
var speakers = sync.OnceValues(func() ([2]guard.Speaker, error) {
	root, err := guard.Root()
	if err != nil {
		return [2]guard.Speaker{}, err
	}
	host, err := guard.ReadSpeaker(root, guard.Host)
	if err != nil {
		return [2]guard.Speaker{}, err
	}
	own, err := guard.ReadSpeaker(root, ownCatalogs)
	return [2]guard.Speaker{host, own}, err
})

// said parses the Go tree once using appFacts across app domains, pkg/ui/lang callers, and whole host folders.
var said = sync.OnceValues(func() (*guard.Tree, error) {
	root, err := guard.Root()
	if err != nil {
		return nil, err
	}
	both, err := speakers()
	if err != nil {
		return nil, err
	}
	only := both[1].Folders()
	for _, d := range both[0].Domains {
		if d.Whole {
			only = append(only, d.Folder)
		}
	}
	return guard.Read(root, "", appFacts(both[0].Domains, both[1].Domains), nil, only)
})

// appTree returns the parsed Go tree, skipping if the tree cannot be read or contains parse errors (reported by TestEveryGoFileParses).
func appTree(t *testing.T) *guard.Tree {
	t.Helper()
	tr, err := said()
	if why := guard.Skip(tr, err); why != "" {
		t.Skip(why)
	}
	return tr
}

// appFiles loads all YAML catalog files for both the host and terminal UI once, returning any parse errors.
var appFiles = sync.OnceValues(func() (map[string]guard.Files, []string) {
	root, err := guard.Root()
	if err != nil {
		return nil, []string{err.Error()}
	}
	host, hostProblems := guard.LoadCatalogs(root, guard.Host)
	own, ownProblems := guard.LoadCatalogs(root, ownCatalogs)
	return map[string]guard.Files{guard.Host: host, ownCatalogs: own}, slices.Concat(hostProblems, ownProblems)
})

// appCatalogs returns loaded catalogs, skipping if any file fails to parse (reported by TestAppCatalogFilesAreWhole).
func appCatalogs(t *testing.T) map[string]guard.Files {
	t.Helper()
	files, problems := appFiles()
	if len(problems) > 0 {
		t.Skipf("%d catalog files failed to parse (see TestAppCatalogFilesAreWhole)", len(problems))
	}
	return files
}

// TestEveryAppTextIsInEveryLanguage verifies that every UI string and registry copy entry exists in all 16 languages and that all lang calls use constant English strings in mapped domains.
func TestEveryAppTextIsInEveryLanguage(t *testing.T) {
	tr := appTree(t)
	for _, loose := range tr.Loose {
		t.Error(loose.String())
	}
	for _, missing := range guard.Missing(tr.Texts, appCatalogs(t)) {
		t.Error(missing)
	}
}

// TestAppCatalogsHoldOnlyWhatIsSaid verifies that every key in the terminal UI catalogs corresponds to an active UI string, registry copy entry, or structural name.
func TestAppCatalogsHoldOnlyWhatIsSaid(t *testing.T) {
	tr := appTree(t)
	structural := func(key string) bool {
		english, _ := languages.English(key)
		return english == ""
	}
	for _, unsaid := range guard.Unsaid(tr.Texts, ownCatalogs, appCatalogs(t)[ownCatalogs], structural) {
		t.Error(unsaid)
	}
}

// TestAppTranslationsKeepTheirPlaceholders verifies that every terminal UI translation preserves its English key's format verbs and argument indices.
func TestAppTranslationsKeepTheirPlaceholders(t *testing.T) {
	root, err := guard.Root()
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range languages.ReadWords(filepath.Join(root, filepath.FromSlash(ownCatalogs)), base.Plain(ownCatalogs)).Problems {
		t.Errorf("%s: %s", problem.Where.String(), problem.Text.String())
	}
}

// TestAppPluralFormsOfEachLanguage verifies that every plural entry has the exact CLDR plural forms required by its language.
func TestAppPluralFormsOfEachLanguage(t *testing.T) {
	for _, unformed := range guard.Unformed(ownCatalogs, appCatalogs(t)[ownCatalogs]) {
		t.Error(unformed)
	}
}

// TestEveryAppPluralFormSaysOnlyItsWords verifies that every plural form formats without extra, missing, or mismatched fmt arguments.
func TestEveryAppPluralFormSaysOnlyItsWords(t *testing.T) {
	for _, misformed := range guard.Misformed(ownCatalogs, appCatalogs(t)[ownCatalogs], (*base.Language).N) {
		t.Error(misformed)
	}
}

// TestAppCatalogFilesAreWhole verifies that all 16 languages have valid, consistent domain files with matching duplicate keys and no reserved lang.Marked characters.
func TestAppCatalogFilesAreWhole(t *testing.T) {
	tr := appTree(t)
	files, problems := appFiles()
	for _, problem := range problems {
		t.Error(problem)
	}
	for _, whole := range guard.Whole(tr.Texts, files) {
		t.Error(whole)
	}
}

// TestNoAppTextLeftOutside verifies that all user-facing sentences in whole-localized app folders are wrapped in lang calls.
func TestNoAppTextLeftOutside(t *testing.T) {
	for _, outside := range appTree(t).Outside {
		t.Error(outside.String())
	}
}

// TestEveryAppMessageCallIsTyped verifies that every lang call site in the analyzed folders resolves to a known typed receiver across build configurations.
func TestEveryAppMessageCallIsTyped(t *testing.T) {
	for _, call := range appTree(t).Untyped {
		t.Error(call.String())
	}
}

// TestGuardTellsTheKitLanguage verifies that the guard detects pkg/ui/lang receivers, aliased imports, and non-constant keys in testdata/guard fixtures.
func TestGuardTellsTheKitLanguage(t *testing.T) {
	root, err := guard.Root()
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := guard.Proof(root, ownProof, appFacts())
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range wrong {
		t.Error(line)
	}
}

// TestTheAppCarriesItsWords verifies that the terminal UI embeds all 16 languages, falls back to them before and after server catalog responses, and protects bundled app keys from pack overrides once registered.
func TestTheAppCarriesItsWords(t *testing.T) {
	catalogs := appCatalogs(t)
	hostKeys := map[string]bool{}
	for _, byName := range catalogs[guard.Host] {
		for _, catalog := range byName {
			for key := range catalog {
				hostKeys[key] = true
			}
		}
	}
	var registered, alone languages.Registry
	registered.Register(languages.Carrying(Locales()))
	for _, id := range guard.Carried() {
		if !languages.Carries(id, bundle()) || !registered.Speaks(id) {
			t.Errorf("missing bundled catalog for language %s after registering terminal UI translations", id)
		}
		before := languages.Carried(id, bundle())
		after := languageOf(&languagesv1.CatalogResponse{Language: &languagesv1.Language{Id: id}})
		for _, name := range slices.Sorted(maps.Keys(catalogs[ownCatalogs][id])) {
			for _, key := range slices.Sorted(maps.Keys(catalogs[ownCatalogs][id][name])) {
				if !before.Has(key) || !after.Has(key) {
					t.Errorf("window missing translation in %s for %q from %s.yaml", id, key, name)
				}
				if !registered.Replaces(id, key) {
					t.Errorf("pack allowed to override registered terminal UI key in %s for %q from %s.yaml", id, key, name)
				}
				if !hostKeys[key] && alone.Replaces(id, key) {
					t.Errorf("pack blocked from providing key in %s for %q (%s.yaml) when no frontend is registered", id, key, name)
				}
			}
		}
	}
}
