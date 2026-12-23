package languages

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"golang.org/x/text/feature/plural"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/internal/languages/internal/guard"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// carriedDir is the fixture for a program that embeds the server: Go code that says its own words, and the locales folder it carries.
const carriedDir = "internal/languages/testdata/carried"

// The fixture carries these keys: a text only it says, and the host's word for the language setting.
const (
	welcome = "Welcome back, %s."
	shared  = "Language"
)

// saved is the catalog key for the plural the fixture carries.
var saved = lang.Key("Saved %d notes.", "Saved %d note.", "", true, false)

// carriedFiles returns the fixture the way an embedding program gives its catalogs to the server: a filesystem with the locales folder
// at its root.
func carriedFiles(t *testing.T) fs.FS {
	t.Helper()
	root, err := guard.Root()
	if err != nil {
		t.Fatal(err)
	}
	return os.DirFS(filepath.Join(root, filepath.FromSlash(carriedDir)))
}

// carriedHost returns a languages host over a new settings folder, with no environment variable choosing its catalogs or language.
func carriedHost(t *testing.T) (*Languages, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(languagesconfig.FolderVariable, "")
	t.Setenv(languagesconfig.UseVariable, "")
	settings := config.New(dir)
	t.Cleanup(func() { settings.Close() })
	return New(settings), settings
}

// sourcesOf returns the catalog sources for id, described in English.
func sourcesOf(l *Languages, cfg *config.Config, id string) []string {
	var out []string
	for _, source := range l.Sources(cfg, id) {
		out = append(out, source.String())
	}
	return out
}

// TestARegistryCarriesTheProgramsCatalogs verifies that a registry with a carried bundle speaks a language only the bundle has and
// keeps extension packs from overriding carried words, and that Carried, Carries and Layers read the bundle with host words first.
func TestARegistryCarriesTheProgramsCatalogs(t *testing.T) {
	var registered, alone Registry
	registered.Register(Carrying(carriedFiles(t)))
	bundles := registered.carried()
	if len(bundles) != 1 {
		t.Fatalf("the registry carries %d bundles, want 1", len(bundles))
	}
	carried := bundles[0]
	for _, problem := range carried.problems {
		t.Errorf("%s: %s", problem.Where.String(), problem.Text.String())
	}
	if alone.Speaks("nl") || !registered.Speaks("nl") || !registered.Speaks("nl-BE") {
		t.Error("only the registry that carries Dutch speaks it, for a regional tag as well")
	}
	for _, id := range []string{"nl", "de"} {
		for _, key := range []string{welcome, saved, shared} {
			if !registered.Replaces(id, key) {
				t.Errorf("an extension pack may override the carried %q in %s", key, id)
			}
		}
		for _, key := range []string{welcome, saved} {
			if alone.Replaces(id, key) {
				t.Errorf("an extension pack is kept from %q in %s with nothing carried", key, id)
			}
		}
	}
	if !alone.Replaces("de", shared) {
		t.Errorf("an extension pack may override the host's %q in German", shared)
	}
	if Carries("nl") || !Carries("nl", carried) || !Carries("de", carried) || !Carries("en") {
		t.Error("Carries does not tell that only the carried bundle has Dutch")
	}
	dutch := Carried("nl", carried)
	for _, key := range []string{welcome, saved, shared} {
		if !dutch.Has(key) {
			t.Errorf("Carried(nl) is missing %q", key)
		}
	}
	if Carried("en", carried) != lang.English() {
		t.Error("Carried(en) with no English catalog is not English")
	}
	host := bundle().catalogs["de"][shared].Text
	if own := carried.catalogs["de"][shared].Text; own == "" || own == host {
		t.Fatalf("the fixture translates %q into German as %q, which must differ from the host's %q", shared, own, host)
	}
	if got := Carried("de", carried).T(shared); got != host {
		t.Errorf("Carried(de) says %q as %q, want the host's %q", shared, got, host)
	}
	if layers := carried.Layers("nl-BE"); len(layers) != 1 {
		t.Errorf("Layers(nl-BE) = %d catalogs, want the Dutch one", len(layers))
	} else if _, ok := layers[0][welcome]; !ok {
		t.Error("Layers(nl-BE) does not give the Dutch catalog")
	}
	if layers := carried.Layers("fr"); len(layers) != 0 {
		t.Errorf("Layers(fr) = %d catalogs, want 0", len(layers))
	}
}

// TestTheHostServesTheCarriedCatalogs verifies that the catalogs a program carries reach everything the languages host serves once the
// embedded start registers them: the language list, the cached languages, the merged entries with host words first, the sources, the
// problems, the coverage reference, the export of missing texts and the endonyms extension packs may set.
func TestTheHostServesTheCarriedCatalogs(t *testing.T) {
	l, cfg := carriedHost(t)
	if slices.Contains(l.Ids(cfg), "nl") || l.Speaks("nl") {
		t.Fatal("Dutch is available before a program carries Dutch catalogs")
	}
	before := l.Language(cfg, "nl")
	// The embedded start registers the catalogs on the host's own registry, which the plugins share.
	registry, carrier := &l.Registry, Carrying(carriedFiles(t))
	registry.Register(carrier)
	carried := carrier.(Carrier).Carried()
	ids := l.Ids(cfg)
	if ids[0] != "en" || !slices.Contains(ids, "nl") || !slices.Contains(ids, "de") || !l.Has(cfg, "nl") {
		t.Errorf("Ids() = %v, want English first, the host languages and Dutch", ids)
	}
	if id, ok := l.Resolve(cfg, "nl_NL.UTF-8"); !ok || id != "nl" {
		t.Errorf("Resolve(nl_NL.UTF-8) = %q, %v, want nl", id, ok)
	}
	if !l.Speaks("nl") || !l.Replaces("nl", welcome) || !l.Replaces("de", saved) {
		t.Error("the host lets extension packs override the carried words")
	}
	dutch := l.Language(cfg, "nl")
	if dutch == before || before.Has(welcome) || !dutch.Has(welcome) || !dutch.Has(saved) {
		t.Error("the cached Dutch language was not built again with the carried catalogs")
	}
	entries := l.Entries(cfg, "de")
	if got, want := entries[shared].Text, bundle().catalogs["de"][shared].Text; got != want {
		t.Errorf("Entries(de)[%q] = %q, want the host's %q", shared, got, want)
	}
	if got, want := entries[welcome].Text, carried.catalogs["de"][welcome].Text; got == "" || got != want {
		t.Errorf("Entries(de)[%q] = %q, want the carried %q", welcome, got, want)
	}
	if !entries[saved].Plural() {
		t.Errorf("Entries(de) is missing the carried plural %q", saved)
	}
	hosting := lang.T("bundled icebath catalogs").String()
	carrying := lang.T("catalogs carried by the program running this server").String()
	for id, want := range map[string][]string{"nl": {carrying}, "de": {hosting, carrying}, "fr": {hosting}} {
		if got := sourcesOf(l, cfg, id); !slices.Equal(got, want) {
			t.Errorf("Sources(%s) = %q, want %q", id, got, want)
		}
	}
	for _, problem := range l.Problems(cfg) {
		t.Errorf("%s: %s", problem.Where.String(), problem.Text.String())
	}
	reference := l.Reference(cfg)
	for _, key := range []string{welcome, saved, shared} {
		if !reference[key] {
			t.Errorf("Reference() is missing the carried %q", key)
		}
	}
	if said, want := l.Said(cfg, "nl", reference), len(carried.catalogs["nl"]); said != want {
		t.Errorf("Said(nl) = %d, want the %d texts the program carries in Dutch", said, want)
	}
	exported := func(id string) string {
		t.Helper()
		path, texts, err := l.Export(cfg, id)
		if err != nil {
			t.Fatalf("Export(%s) failed: %v", id, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if texts == 0 {
			t.Errorf("Export(%s) found nothing to translate", id)
		}
		return string(data)
	}
	spanish := exported("es")
	for _, key := range []string{welcome, saved} {
		if !strings.Contains(spanish, quoted(key)+":") {
			t.Errorf("Export(es) leaves out the carried %q", key)
		}
	}
	if strings.Contains(spanish, quoted(shared)+":") {
		t.Errorf("Export(es) lists %q, which the host translates", shared)
	}
	dutchMissing := exported("nl")
	if strings.Contains(dutchMissing, quoted(welcome)+":") {
		t.Errorf("Export(nl) lists %q, which the program carries in Dutch", welcome)
	}
	if !strings.Contains(dutchMissing, quoted("bundled icebath catalogs")+":") {
		t.Error("Export(nl) leaves out host texts that Dutch catalogs lack")
	}
	// An extension pack sets the endonym for a language no catalog carries, never for a carried language.
	registry.Register(Packs{{Language: "nl", Endonym: "Pakket", Source: lang.Plain("pack"), Catalog: lang.Catalog{}, Version: "1"},
		{Language: "sv", Endonym: "Paket", Source: lang.Plain("pack"), Catalog: lang.Catalog{}, Version: "1"}})
	if got, want := l.Language(cfg, "nl").Endonym(), known("nl").Endonym; got != want {
		t.Errorf("Language(nl).Endonym() = %q, want %q rather than the pack endonym", got, want)
	}
	if got := l.Language(cfg, "sv").Endonym(); got != "Paket" {
		t.Errorf("Language(sv).Endonym() = %q, want the pack's Paket", got)
	}
}

// TestTheHostReportsBrokenCarriedCatalogs verifies that catalogs a program gives outside a locales folder, and a carried translation
// with placeholders that differ from the English text, are problems the host reports and translate nothing.
func TestTheHostReportsBrokenCarriedCatalogs(t *testing.T) {
	l, cfg := carriedHost(t)
	registry := &l.Registry
	registry.Register(Carrying(fstest.MapFS{"nl/notes.yaml": {Data: []byte("\"Language\": \"Taal\"\n")}}))
	registry.Register(Carrying(fstest.MapFS{"locales/de/notes.yaml": {Data: []byte("\"Welcome back, %s.\": \"Willkommen zurück.\"\n")}}))
	carrying := lang.T("catalogs carried by the program running this server")
	problems := l.Problems(cfg)
	if len(problems) != 2 {
		t.Errorf("Problems() = %d problems, want the missing locales folder and the mismatched placeholder", len(problems))
	}
	if !slices.ContainsFunc(problems, func(p Problem) bool {
		return p.Where.String() == carrying.String() && p.Text.Key() == "The %s folder could not be read: %s."
	}) {
		t.Error("Problems() does not report the carried catalogs outside a locales folder")
	}
	if !slices.ContainsFunc(problems, func(p Problem) bool {
		return p.Where.String() == lang.T("%s, in %s", "de/notes.yaml", carrying).String() && p.Language == "de" &&
			p.Text.Key() == "Translation for %q has mismatched placeholders."
	}) {
		t.Error("Problems() does not report the carried translation with mismatched placeholders")
	}
	if l.Speaks("nl") || slices.Contains(l.Ids(cfg), "nl") {
		t.Error("catalogs outside a locales folder carry Dutch")
	}
	if _, ok := l.Entries(cfg, "de")[welcome]; ok {
		t.Errorf("Entries(de) serves the mismatched translation of %q", welcome)
	}
}

// TestTheCarriedFixtureSaysWhatItCarries verifies the fixture the way the catalog guard checks the host: the Go code says only constant
// texts in a mapped domain, both languages translate every text with matching placeholders and plural forms, and every catalog key is a
// text the code says.
func TestTheCarriedFixtureSaysWhatItCarries(t *testing.T) {
	root, err := guard.Root()
	if err != nil {
		t.Fatal(err)
	}
	catalogs := carriedDir + "/" + Folder
	speaker, err := guard.ReadSpeaker(root, catalogs)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := guard.Read(root, carriedDir, guard.Facts{Copy: guard.HostCopy(), Domains: speaker.Domains})
	if err != nil {
		t.Fatal(err)
	}
	for _, unread := range tr.Unread {
		t.Errorf("%s: failed to parse Go file", unread)
	}
	for _, finding := range slices.Concat(tr.Loose, tr.Untyped, tr.Outside) {
		t.Error(finding.String())
	}
	said := map[string]bool{}
	for _, text := range tr.Texts {
		said[text.Key] = true
	}
	if want := []string{shared, saved, welcome}; !slices.Equal(slices.Sorted(maps.Keys(said)), slices.Sorted(slices.Values(want))) {
		t.Errorf("the fixture says %q, want %q", slices.Sorted(maps.Keys(said)), want)
	}
	files, problems := guard.LoadCatalogs(root, catalogs)
	for _, problem := range problems {
		t.Error(problem)
	}
	ids := slices.Sorted(maps.Keys(files))
	if !slices.Equal(ids, []string{"de", "nl"}) {
		t.Errorf("the fixture carries %v, want [de nl]", ids)
	}
	for _, text := range tr.Texts {
		for _, id := range ids {
			if _, ok := files[id][text.Domain.Domain][text.Key]; !ok {
				t.Errorf("%s/%s/%s.yaml is missing %q, said at %s", catalogs, id, text.Domain.Domain, text.Key, text.At)
			}
		}
	}
	for _, unsaid := range guard.Unsaid(tr.Texts, catalogs, files, structural) {
		t.Error(unsaid)
	}
	for _, unformed := range guard.Unformed(catalogs, files) {
		t.Error(unformed)
	}
	for _, misformed := range guard.Misformed(catalogs, files, (*lang.Language).N) {
		t.Error(misformed)
	}
	for _, problem := range ReadWords(filepath.Join(root, filepath.FromSlash(catalogs)), lang.Plain(catalogs)).Problems {
		t.Errorf("%s: %s", problem.Where.String(), problem.Text.String())
	}
}

// TestAClientCarriesItsWordsForItsOwnWindows verifies the catalogs a client carries over the network: the host leaves out what does
// not fit and says why, a view of that client covers them while a view of another client never does and the host's own view covers
// every client's, the bundled words win on a collision, extension packs cannot override them, a carry of the same catalogs changes
// nothing, and dropping them or carrying nothing forgets them, each change raising one languages change.
func TestAClientCarriesItsWordsForItsOwnWindows(t *testing.T) {
	l, cfg := carriedHost(t)
	changes := hooks.NewChanges()
	l.Changing(changes)
	var heard []hooks.Change
	defer changes.Listen(func(change hooks.Change) { heard = append(heard, change) })()
	const broken, unsaid = "Broken %s", "Only in English."
	dutch := Spoken{Language: "NL", Catalog: lang.Catalog{welcome: {Text: "Welkom terug, %s."}, shared: {Text: "Taal"},
		saved:  {Forms: map[plural.Form]string{plural.One: "%d notitie opgeslagen.", plural.Other: "%d notities opgeslagen."}},
		broken: {Text: "Kapot"}, "Empty": {}}}
	german := Spoken{Language: "de", Catalog: lang.Catalog{welcome: {Text: "Willkommen zurück, %s."}, shared: {Text: "Sprachwahl"},
		saved: {Forms: map[plural.Form]string{plural.Other: "%d Notizen gespeichert."}}}}
	klingon := Spoken{Language: "tlh", Endonym: "tlhIngan Hol", Catalog: lang.Catalog{welcome: {Text: "nuqneH, %s."}}}
	spoken := []Spoken{dutch, german, klingon, {Language: "en", Catalog: lang.Catalog{welcome: {Text: "Hello again, %s."}}},
		{Language: "not a tag!", Catalog: lang.Catalog{welcome: {Text: "?"}}}}
	stamp := l.Stamp()
	held := l.Carry("acme", spoken, []string{unsaid})
	if len(held.Problems) != 4 {
		t.Errorf("Carry problems = %d, want the mismatched placeholder, the missing German plural form, English and the bad tag", len(held.Problems))
	}
	for _, want := range []string{"Translation for %q has mismatched placeholders.", "Plural entry %q gives the forms %s, but %s uses %s.",
		"English is the language every text is written in, so its catalog is left out.",
		"%q is not a language id, so its catalog is left out."} {
		if !slices.ContainsFunc(held.Problems, func(p Problem) bool { return p.Text.Key() == want }) {
			t.Errorf("Carry problems leave out %q", want)
		}
	}
	if held.Languages != 3 || held.Texts != 6 {
		t.Errorf("Carry holds %d languages and %d texts, want nl, de and tlh, and the six texts of the client", held.Languages, held.Texts)
	}
	if len(heard) != 1 || heard[0].Topic != hooks.ChangedLanguages || !slices.Equal(heard[0].IDs, []string{"acme"}) {
		t.Errorf("the carry raised %+v, want one languages change for acme", heard)
	}
	if l.Stamp() == stamp {
		t.Error("Stamp() did not change when a client carried catalogs")
	}
	acme, zed := l.Of("acme"), l.Of("zed")
	if !slices.Contains(acme.Ids(cfg), "nl") || !slices.Contains(l.Ids(cfg), "nl") || slices.Contains(zed.Ids(cfg), "nl") {
		t.Error("Dutch is not a language of acme's windows and the host's view alone")
	}
	if id, ok := acme.Resolve(cfg, "nl_NL.UTF-8"); !ok || id != "nl" {
		t.Errorf("acme resolves nl_NL.UTF-8 to %q, %v, want nl", id, ok)
	}
	reference := acme.Reference(cfg)
	for _, key := range []string{welcome, saved, broken, unsaid, "Empty"} {
		if !reference[key] || zed.Reference(cfg)[key] {
			t.Errorf("%q is not known to acme's windows alone", key)
		}
	}
	if said := acme.Said(cfg, "nl", reference); said != 3 {
		t.Errorf("acme's Dutch translates %d texts, want welcome, saved and the host's word", said)
	}
	if got := acme.Language(cfg, "nl").T(welcome, "Ada"); got != "Welkom terug, Ada." {
		t.Errorf("acme's Dutch says %q", got)
	}
	if got, want := acme.Language(cfg, "de").T(shared), bundle().catalogs["de"][shared].Text; got != want {
		t.Errorf("acme's German says %q as %q, want the host's %q", shared, got, want)
	}
	if entries := acme.Entries(cfg, "de"); entries[welcome].Text != "Willkommen zurück, %s." || entries[saved].Plural() {
		t.Errorf("acme's German entries hold %q and %v, want the carried welcome and no unfit plural", entries[welcome].Text, entries[saved])
	}
	if got := acme.Language(cfg, "tlh").Endonym(); got != "tlhIngan Hol" {
		t.Errorf("the language only acme carries is named %q, want the name it gave", got)
	}
	carriedBy := lang.T("catalogs the client %s carries", "acme").String()
	if got := sourcesOf(l, cfg, "nl"); !slices.Equal(got, []string{carriedBy}) {
		t.Errorf("Sources(nl) = %q, want %q", got, carriedBy)
	}
	if !l.Speaks("nl") || !l.Replaces("nl", welcome) || !l.Replaces("de", welcome) {
		t.Error("an extension pack may override a word acme carries")
	}
	if id, by := acme.Pick(cfg, "", []string{"xx", "nl-BE"}); id != "nl" || by != PickedComputer {
		t.Errorf("acme picks %q by %q, want nl by the computer", id, by)
	}
	if id, by := acme.Pick(cfg, "German", []string{"nl"}); id != "de" || by != PickedOwn {
		t.Errorf("acme picks %q by %q, want de by its own choice", id, by)
	}
	if id, by := zed.Pick(cfg, "", []string{"nl"}); id != "en" || by != PickedEnglish {
		t.Errorf("zed picks %q by %q, want English, as it carries no Dutch", id, by)
	}
	path, _, err := acme.Export(cfg, "fr")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), quoted(unsaid)+":") || !strings.Contains(string(data), quoted(welcome)+":") {
		t.Error("acme's export leaves out the texts it carries")
	}
	if again := l.Carry("acme", spoken, []string{unsaid}); again.Texts != held.Texts || len(heard) != 1 {
		t.Errorf("carrying the same catalogs again raised %d changes, want none", len(heard)-1)
	}
	l.Drop("acme")
	if slices.Contains(acme.Ids(cfg), "nl") || l.Speaks("nl") || len(heard) != 2 || l.Stamp() != stamp {
		t.Error("dropping acme's catalogs left them, raised no change, or kept the stamp of the carry")
	}
	l.Carry("acme", []Spoken{dutch}, nil)
	if nothing := l.Carry("acme", nil, nil); nothing.Texts != 0 || nothing.Languages != 0 || l.Speaks("nl") || len(heard) != 4 {
		t.Errorf("carrying nothing holds %+v with %d changes, want nothing held and a change for each carry", nothing, len(heard))
	}
}
