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
	// The terminal app's catalogs folder below the root
	ownCatalogs = "internal/languages/app/locales"
	// Folder with the Go files that prove the guard with the terminal app's facts
	ownProof = "internal/languages/app/testdata/guard"
)

// The facts for how the terminal app says its texts, on top of the host's facts: the kit's message library, the fields with registry copy
// in the kit's screens and key actions, and the domains the speakers give
func appFacts(domains ...[]guard.Domain) guard.Facts {
	fields := guard.HostCopy()
	fields[guard.Module+"/pkg/tui.Screen"] = []string{"Title", "Short", "Where"}
	fields[guard.Module+"/pkg/ui/keys.Action"] = []string{"Label", "Doc"}
	return guard.Facts{Libraries: []string{guard.Module + "/pkg/ui/lang"}, Copy: fields, Domains: slices.Concat(domains...)}
}

// Both speakers, read once: the host first, then the terminal app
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

// Reads the tree once with the terminal app's facts. It reads the folders the app's domains file gives, every package with a file that
// imports the kit's message library, and the host's whole folders, which have the registry copy a catalog key may match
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

// The tree the terminal app reads. The test skips while the tree can't be read or a Go file in it does not parse, which the host's
// TestEveryGoFileParses reports alone
func appTree(t *testing.T) *guard.Tree {
	t.Helper()
	tr, err := said()
	if why := guard.Skip(tr, err); why != "" {
		t.Skip(why)
	}
	return tr
}

// Both speakers' catalogs file by file, by catalogs folder, read once, and the files that do not parse
var appFiles = sync.OnceValues(func() (map[string]guard.Files, []string) {
	root, err := guard.Root()
	if err != nil {
		return nil, []string{err.Error()}
	}
	host, hostProblems := guard.LoadCatalogs(root, guard.Host)
	own, ownProblems := guard.LoadCatalogs(root, ownCatalogs)
	return map[string]guard.Files{guard.Host: host, ownCatalogs: own}, slices.Concat(hostProblems, ownProblems)
})

// Both speakers' catalogs for a test that checks their words. The test skips while a file does not parse, which
// TestAppCatalogFilesAreWhole reports alone
func appCatalogs(t *testing.T) map[string]guard.Files {
	t.Helper()
	files, problems := appFiles()
	if len(problems) > 0 {
		t.Skipf("%d catalog files do not parse, and TestAppCatalogFilesAreWhole lists them", len(problems))
	}
	return files
}

// Every text the kit and the Language screen say, through a message or as registry copy in a whole folder, is in its domain file in each
// of the sixteen languages, and so is every text the other folders this test reads say. Fails naming each language and file with the YAML
// lines that fix it. It also fails naming the file and line for a message with English that is not constant, for a message function or a
// language's method passed as a value, and for a message in a folder without a domain
func TestEveryAppTextIsInEveryLanguage(t *testing.T) {
	tr := appTree(t)
	for _, loose := range tr.Loose {
		t.Error(loose.String())
	}
	for _, missing := range guard.Missing(tr.Texts, appCatalogs(t)) {
		t.Error(missing)
	}
}

// Every key in the terminal app's domain files is a text a folder in that domain says, registry copy in the tree, or a structural name.
// Fails naming each key the tree no longer says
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

// Every translation in the terminal app's catalogs takes the same arguments and verbs as its English, which the languages host checks
// when it reads a catalog folder. Fails naming the file, the entry and the difference
func TestAppTranslationsKeepTheirPlaceholders(t *testing.T) {
	root, err := guard.Root()
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range languages.ReadWords(filepath.Join(root, filepath.FromSlash(ownCatalogs)), base.Plain(ownCatalogs)).Problems {
		t.Errorf("%s: %s", problem.Where.String(), problem.Text.String())
	}
}

// Every plural entry in the terminal app's catalogs has exactly the forms its language's CLDR rules use for whole numbers. Fails naming
// the entry, its forms and the forms the language needs
func TestAppPluralFormsOfEachLanguage(t *testing.T) {
	for _, unformed := range guard.Unformed(ownCatalogs, appCatalogs(t)[ownCatalogs]) {
		t.Error(unformed)
	}
}

// Every form of every plural entry in the terminal app's catalogs says its own words and nothing else. Fails naming the language, the
// file, the entry, the form and the words it said
func TestEveryAppPluralFormSaysOnlyItsWords(t *testing.T) {
	for _, misformed := range guard.Misformed(ownCatalogs, appCatalogs(t)[ownCatalogs], (*base.Language).N) {
		t.Error(misformed)
	}
}

// The terminal app's catalogs and the host's are the sixteen languages, each speaker with the same domain files in every language, and
// every file parses. A key in two files for a language, in one speaker or in both, has the same words in both. No English, form or
// context in a key or at a call site has a character from the key marks (lang.Marked). Fails naming each difference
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

// In the folders the terminal app's domains file marks whole, every sentence for people goes through a message. Fails naming the file
// and the sentence
func TestNoAppTextLeftOutside(t *testing.T) {
	for _, outside := range appTree(t).Outside {
		t.Error(outside.String())
	}
}

// The types from a build that builds the file decide every call by a message's name in the folders this test reads, a message function
// in the kit's message library included. Fails naming the file and line for each call on a receiver its build could not type, and for
// each call in a file that no build for any platform, cgo setting and tag set builds, with the reason
func TestEveryAppMessageCallIsTyped(t *testing.T) {
	for _, call := range appTree(t).Untyped {
		t.Error(call.String())
	}
}

// The guard tells a language from any other receiver with the terminal app's facts, on the Go files in the app's testdata/guard: both
// message libraries imported under other names say messages, and a message with English that is not constant counts as loose. Each line
// with a "// want" mark yields what the mark wants, and no other line yields anything. Fails naming each line that yields something else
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

// The terminal app carries its words for each of the sixteen languages, and a window says every text in the app's catalogs with them,
// before its server answers and after a server without the terminal app answers. Once the words are registered with the languages host,
// they count as icebath's own words, so the host speaks each language with them and a pack can't replace them. With no frontend
// registered, the host leaves the app's texts to packs. Fails naming the language and the text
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
	registered.Register(words{})
	for _, id := range guard.Carried() {
		if !languages.Carries(id, bundle()) || !registered.Speaks(id) {
			t.Errorf("with the terminal app's words, icebath lacks catalogs for %s", id)
		}
		before := languages.Carried(id, bundle())
		after := languageOf(&languagesv1.CatalogResponse{Language: &languagesv1.Language{Id: id}})
		for _, name := range slices.Sorted(maps.Keys(catalogs[ownCatalogs][id])) {
			for _, key := range slices.Sorted(maps.Keys(catalogs[ownCatalogs][id][name])) {
				if !before.Has(key) || !after.Has(key) {
					t.Errorf("a window lacks words in %s for %q from %s.yaml", id, key, name)
				}
				if !registered.Replaces(id, key) {
					t.Errorf("a pack may replace the terminal app's words in %s for %q from %s.yaml", id, key, name)
				}
				if !hostKeys[key] && alone.Replaces(id, key) {
					t.Errorf("with no frontend, the host keeps a pack from giving words in %s for %q from %s.yaml", id, key, name)
				}
			}
		}
	}
}
