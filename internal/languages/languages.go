// Package languages manages the translation catalogs icebath bundles, those a program that embeds the server carries for its own words,
// those a client carries over the network for its own words, profile catalogs and extension packs, and resolves the active language for
// profiles, client windows, requests, and sessions.
package languages

import (
	"cmp"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Embedded host translation catalogs organized by language and domain.
//
//go:embed locales
var bundledFiles embed.FS

// Folder is the subdirectory name for profile and bundled translation catalogs.
const Folder = "locales"

// Domains is the manifest file mapping source directories to catalog domain names.
const Domains = "domains.yaml"

// Pack contains translations contributed by an extension for a single language.
type Pack struct {
	// Language ID (either a bundled language or a custom one).
	Language string
	// Display name (endonym) and text direction for custom languages, ignored for bundled languages.
	Endonym string
	RTL     bool
	// User-facing source label, such as the extension name.
	Source  lang.Text
	Catalog lang.Catalog
	// Version fingerprint used to invalidate cached language instances when source files change.
	Version string
}

// Registrant brings extension language packs to the languages host, and built-in catalogs as well when it is a Carrier.
type Registrant interface {
	// Packs returns extension language packs for cfg, or nil if the registrant only carries a Bundle.
	Packs(cfg *config.Config) []Pack
}

// Packs is a static Registrant slice.
type Packs []Pack

func (p Packs) Packs(*config.Config) []Pack { return p }

// Carrier is a registrant that carries the built-in catalogs a program bundles for its own words when it embeds the server.
type Carrier interface {
	Carried() *Bundle
}

// Carrying returns a registrant that carries the catalogs bundled in files, a filesystem with a locales folder at its root laid out
// like the host catalogs: locales/domains.yaml beside locales/<id>/<domain>.yaml.
func Carrying(files fs.FS) Registrant {
	return carrying{bundle: readBundle(files, lang.T("catalogs carried by the program running this server"))}
}

// carrying is a registrant with a bundle read from a filesystem and no packs.
type carrying struct {
	bundle *Bundle
}

func (carrying) Packs(*config.Config) []Pack { return nil }
func (c carrying) Carried() *Bundle          { return c.bundle }

// Registry holds the registrants of the languages host, and of registries nested in it.
type Registry struct {
	registrants []Registrant
	// Parent Languages instance set upon registration.
	host *Languages
}

// Register appends registrant.
func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Packs returns all registered extension packs for cfg in registration order.
func (r *Registry) Packs(cfg *config.Config) []Pack {
	var packs []Pack
	for _, registrant := range r.registrants {
		packs = append(packs, registrant.Packs(cfg)...)
	}
	return packs
}

// Host returns the languages host the registry is attached to, or nil when it is attached to none.
func (r *Registry) Host() *Languages {
	return r.host
}

// all flattens nested registries into a single slice of registrants.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// carried returns all Carrier bundles in registration order.
func (r *Registry) carried() []*Bundle {
	var bundles []*Bundle
	for _, registrant := range r.all() {
		if carrier, ok := registrant.(Carrier); ok {
			if carried := carrier.Carried(); carried != nil {
				bundles = append(bundles, carried)
			}
		}
	}
	return bundles
}

// bundles returns the bundled catalogs merged with those every program and client carries if attached to a host, or the unmerged
// bundles otherwise.
func (r *Registry) bundles() []*Bundle {
	if r.host != nil {
		return []*Bundle{r.host.bundled(every)}
	}
	return append([]*Bundle{bundle()}, r.carried()...)
}

// Speaks reports whether id (or one of its fallback tags) has built-in host or carried translations, or is English. The catalogs every
// client carries count.
func (r *Registry) Speaks(id string) bool {
	bundles := r.bundles()
	return slices.ContainsFunc(lang.Fallbacks(lang.Normalize(id)), func(at string) bool {
		return at == "en" || slices.ContainsFunc(bundles, func(b *Bundle) bool { return b.catalogs[at] != nil })
	})
}

// Replaces reports whether an extension pack entry for id and key would override a built-in host or carried translation. The
// catalogs every client carries count.
func (r *Registry) Replaces(id, key string) bool {
	return r.Speaks(id) && slices.ContainsFunc(r.bundles(), func(b *Bundle) bool { return b.keys[key] })
}

// Stamp returns a stamp of the catalogs Speaks and Replaces read, which changes whenever a program or a client carries other catalogs or
// drops them, so whatever judged extension packs with Replaces judges them again. An unattached registry has no stamp.
func (r *Registry) Stamp() string {
	if r.host == nil {
		return ""
	}
	return r.host.bundled(every).files
}

// Bundle contains embedded translation catalogs loaded from a locales directory.
type Bundle struct {
	layer
	// All catalog keys present in any language of this bundle, and the texts a client carries with no translation yet.
	keys map[string]bool
}

// ReadBundle loads translation catalogs from the locales directory of files, recording any parse errors as problems.
func ReadBundle(files fs.FS) *Bundle {
	return readBundle(files, lang.T("bundled icebath catalogs"))
}

// readBundle loads translation catalogs from the locales directory of files as a bundle described by where, recording a missing or
// unreadable locales folder and any parse errors as problems.
func readBundle(files fs.FS, where lang.Text) *Bundle {
	b := &Bundle{keys: map[string]bool{}}
	tree, err := fs.Sub(files, Folder)
	if err == nil {
		_, err = fs.ReadDir(tree, ".")
	}
	if err != nil {
		b.layer = layer{catalogs: map[string]lang.Catalog{}, where: where,
			problems: []Problem{{Where: where, Text: lang.T("The %s folder could not be read: %s.", Folder, err)}}}
		return b
	}
	b.layer = readFolder(tree, where)
	for _, catalog := range b.catalogs {
		for key := range catalog {
			b.keys[key] = true
		}
	}
	return b
}

// Layers returns catalogs from b for id and its fallback tags in precedence order.
func (b *Bundle) Layers(id string) []lang.Catalog {
	var layers []lang.Catalog
	for _, at := range lang.Fallbacks(lang.Normalize(id)) {
		if catalog := b.catalogs[at]; catalog != nil {
			layers = append(layers, catalog)
		}
	}
	return layers
}

// merged combines multiple bundles into one, keeping the first bundle's entry and language name on key collisions and the description of
// every bundle that has a catalog for a language. generation stamps the merged bundle, so a cached language built from an earlier merge
// is built again.
func merged(bundles []*Bundle, generation int) *Bundle {
	if len(bundles) == 1 {
		return bundles[0]
	}
	out := &Bundle{layer: layer{catalogs: map[string]lang.Catalog{}, where: lang.T("bundled icebath catalogs"),
		files: "\x04" + strconv.Itoa(generation), from: map[string][]lang.Text{}, named: map[string]lang.Known{}}, keys: map[string]bool{}}
	for _, b := range bundles {
		out.problems = append(out.problems, b.problems...)
		for id, catalog := range b.catalogs {
			kept := out.catalogs[id]
			if kept == nil {
				kept = lang.Catalog{}
				out.catalogs[id] = kept
			}
			for key, entry := range catalog {
				if _, have := kept[key]; !have {
					kept[key] = entry
				}
			}
			out.from[id] = append(out.from[id], b.origins(id)...)
		}
		for id, known := range b.named {
			if _, have := out.named[id]; !have {
				out.named[id] = known
			}
		}
		for key := range b.keys {
			out.keys[key] = true
		}
	}
	return out
}

// bundle lazily loads the embedded host catalog bundle.
var bundle = sync.OnceValue(func() *Bundle { return ReadBundle(bundledFiles) })

// Carried returns a Language built from the host and given carried bundles for id.
func Carried(id string, carried ...*Bundle) *lang.Language {
	id = lang.Normalize(id)
	known, _ := lang.Describe(id)
	bundles := append([]*Bundle{bundle()}, carried...)
	var layers []lang.Catalog
	for _, at := range lang.Fallbacks(id) {
		for _, b := range bundles {
			if catalog := b.catalogs[at]; catalog != nil {
				layers = append(layers, catalog)
			}
		}
	}
	if len(layers) == 0 && id == "en" {
		return lang.English()
	}
	return lang.New(known, layers...)
}

// Carries reports whether id is English or has a catalog in the host or given carried bundles.
func Carries(id string, carried ...*Bundle) bool {
	id = lang.Normalize(id)
	return id == "en" || bundle().catalogs[id] != nil || slices.ContainsFunc(carried, func(b *Bundle) bool { return b.catalogs[id] != nil })
}

// every is the scope of a call made for no client in particular, which covers the catalogs every client carries. No client name, which
// is lowercase letters, digits, dots, dashes and underscores, can take it.
const every = "\x00every"

// Languages is the languages host: the catalogs icebath bundles, those the program running the server and its clients carry, profile
// catalogs and extension packs, and the languages built from them.
type Languages struct {
	Registry
	config *config.Config
	// changes carries the languages change raised whenever a client carries other catalogs or drops them, nil before Changing
	changes atomic.Pointer[hooks.Changes]
	mu      sync.Mutex
	// Cached Language instances keyed by profile, ID and scope, invalidated when layer fingerprints change.
	made map[string]*made
	// Cached directory layers keyed by path, refreshed after the cache TTL.
	read map[string]*readLayer
	// Catalogs client programs carried over the network for their own words, by client name
	clients map[string]*Bundle
	// Bundled catalogs merged with those carried, by scope: every, the name of a client that carries catalogs, or "" for the bundled and
	// program catalogs alone
	speaking map[string]*speaking
	// How many merges were made, which stamps each merged bundle
	merges int
}

// speaking is a merged bundle and the bundles it was merged from.
type speaking struct {
	bundle *Bundle
	from   []*Bundle
}

// layer stores parsed catalogs, validation problems, and file fingerprints for a single catalog source.
type layer struct {
	catalogs map[string]lang.Catalog
	problems []Problem
	files    string
	// User-facing description of the catalog source.
	where lang.Text
	// Source descriptions per language in precedence order, nil when where describes every catalog
	from map[string][]lang.Text
	// Name and direction a client gave a language it carries a catalog of, by language ID
	named map[string]lang.Known
}

// origins returns the source descriptions merged into the catalog for id, or where when the layer has a single source.
func (l layer) origins(id string) []lang.Text {
	if from := l.from[id]; len(from) > 0 {
		return from
	}
	return []lang.Text{l.where}
}

// readLayer caches a filesystem catalog layer with its load timestamp.
type readLayer struct {
	layer
	at time.Time
}

// made caches a compiled *lang.Language alongside its source layer fingerprint.
type made struct {
	language *lang.Language
	of       string
}

// Problem describes a catalog load or validation error.
type Problem struct {
	// Catalog file path or pack source.
	Where lang.Text
	// Target language ID.
	Language string
	Text     lang.Text
}

// fresh is the cache TTL for filesystem catalog directories.
const fresh = 3 * time.Second

// New returns the languages host of cfg and registers the language settings, which accept only a language the host has.
func New(cfg *config.Config) *Languages {
	l := &Languages{config: cfg, made: map[string]*made{}, read: map[string]*readLayer{}, clients: map[string]*Bundle{},
		speaking: map[string]*speaking{}}
	l.Registry.host = l
	languagesconfig.Register(cfg, l.options)
	cfg.Guard(languagesconfig.Use, config.Guard{Check: func(values *config.Config, _ string, value any) error {
		id, _ := value.(string)
		if id = strings.TrimSpace(id); id == "" {
			return nil
		}
		if _, ok := l.Resolve(values, id); !ok {
			return lang.Errorf("%s is not an available language. Pick one of %s.", id, lang.List(l.Ids(values)...))
		}
		return nil
	}})
	return l
}

// Register adds a Registrant to the host and attaches nested registries.
func (l *Languages) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = l
	}
	l.Registry.Register(registrant)
}

// Changing hands the host the carrier it raises a languages change on, with the client's name as its ID, whenever a client carries other
// catalogs or drops them.
func (l *Languages) Changing(changes *hooks.Changes) {
	l.changes.Store(changes)
}

// bundled returns the bundled catalogs merged with those the program running the server carries and those of the clients of scope,
// merging them again whenever any of them changed.
func (l *Languages) bundled(scope string) *Bundle {
	from := append([]*Bundle{bundle()}, l.Registry.carried()...)
	l.mu.Lock()
	defer l.mu.Unlock()
	scope = l.carrying(scope)
	from = append(from, l.carriedIn(scope)...)
	kept := l.speaking[scope]
	if kept == nil || !slices.Equal(kept.from, from) {
		l.merges++
		kept = &speaking{bundle: merged(from, l.merges), from: from}
		l.speaking[scope] = kept
	}
	return kept.bundle
}

// carrying returns the scope whose catalogs a call for scope reads: every, the name of a client that carries catalogs, or "" for a
// client that carries none. l.mu is held.
func (l *Languages) carrying(scope string) string {
	if scope == every || l.clients[scope] != nil {
		return scope
	}
	return ""
}

// carriedIn returns the catalogs the clients of scope carry, ordered by client name. l.mu is held.
func (l *Languages) carriedIn(scope string) []*Bundle {
	switch {
	case scope == every:
		var out []*Bundle
		for _, name := range slices.Sorted(maps.Keys(l.clients)) {
			out = append(out, l.clients[name])
		}
		return out
	case l.clients[scope] != nil:
		return []*Bundle{l.clients[scope]}
	}
	return nil
}

// scoped returns the scope whose catalogs a call for scope reads, as carrying does.
func (l *Languages) scoped(scope string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.carrying(scope)
}

// carriedBy returns the catalogs the program running the server carries, then those of the clients of scope.
func (l *Languages) carriedBy(scope string) []*Bundle {
	out := l.Registry.carried()
	l.mu.Lock()
	defer l.mu.Unlock()
	return append(out, l.carriedIn(l.carrying(scope))...)
}

// Spoken is the catalog of one language a client carries for its own words.
type Spoken struct {
	// Language ID, such as nl or pt-br.
	Language string
	// Name of the language in its native script and its direction, for a language icebath knows no name of. An empty endonym keeps the
	// name icebath knows.
	Endonym string
	RTL     bool
	Catalog lang.Catalog
}

// Held is what the host holds for a client after a carry.
type Held struct {
	// Problems names each catalog and entry the host left out and why.
	Problems []Problem
	// Languages counts the languages the host holds catalogs of, and Texts the distinct texts of the client, translated or not.
	Languages, Texts int
}

// Carry holds the catalogs a client program carries for its own words under its name, in place of what it carried before, and returns
// what it holds. texts are English keys of the client's words that no catalog translates yet. A catalog of a language that is no
// language ID, an English catalog, and each entry whose placeholders or plural forms do not fit the English text or the language are
// left out and named among the problems. Carrying no catalog and no text drops what the client carried. A carry that changes what the
// host holds raises a languages change.
func (l *Languages) Carry(client string, spoken []Spoken, texts []string) Held {
	where := lang.T("catalogs the client %s carries", client)
	b := &Bundle{layer: layer{catalogs: map[string]lang.Catalog{}, where: where, named: map[string]lang.Known{}}, keys: map[string]bool{}}
	var problems []Problem
	for _, each := range spoken {
		id := lang.Normalize(each.Language)
		switch {
		case !lang.Valid(id):
			problems = append(problems, Problem{Where: where, Language: each.Language,
				Text: lang.T("%q is not a language id, so its catalog is left out.", each.Language)})
			continue
		case id == "en":
			problems = append(problems, Problem{Where: where, Language: id,
				Text: lang.T("English is the language every text is written in, so its catalog is left out.")})
			continue
		}
		kept := b.catalogs[id]
		if kept == nil {
			kept = lang.Catalog{}
		}
		unformed := Unformed(id, each.Catalog)
		for _, key := range slices.Sorted(maps.Keys(each.Catalog)) {
			entry := each.Catalog[key]
			b.keys[key] = true
			if entry.Text == "" && len(entry.Forms) == 0 {
				continue
			}
			if why, ok := agrees(key, entry); !ok {
				problems = append(problems, Problem{Where: where, Language: id, Text: why})
				continue
			}
			if given, wrong := unformed[key]; wrong {
				english, _ := English(key)
				problems = append(problems, Problem{Where: where, Language: id, Text: lang.T("Plural entry %q gives the forms %s, but %s uses %s.",
					english, lang.List(formNames(given)...), known(id).English, lang.List(formNames(lang.Needed(id))...))})
				continue
			}
			if _, have := kept[key]; !have {
				kept[key] = entry
			}
		}
		if len(kept) == 0 {
			continue
		}
		b.catalogs[id] = kept
		if endonym := strings.TrimSpace(each.Endonym); endonym != "" || each.RTL {
			if _, have := b.named[id]; !have {
				b.named[id] = lang.Known{ID: id, Endonym: endonym, RTL: each.RTL}
			}
		}
	}
	for _, text := range texts {
		if text != "" {
			b.keys[text] = true
		}
	}
	b.files = "\x05" + fingerprint(b)
	l.mu.Lock()
	before := l.clients[client]
	changed := false
	switch {
	case len(b.keys) == 0:
		changed = before != nil
		delete(l.clients, client)
	case before == nil || before.files != b.files:
		changed = true
		l.clients[client] = b
	}
	if changed {
		l.forget(client)
	}
	held := Held{Problems: problems}
	if kept := l.clients[client]; kept != nil {
		held.Languages, held.Texts = len(kept.catalogs), len(kept.keys)
	}
	l.mu.Unlock()
	if changed {
		l.changed(client)
	}
	return held
}

// Drop forgets the catalogs a client program carried, and raises a languages change when it carried any.
func (l *Languages) Drop(client string) {
	l.mu.Lock()
	_, held := l.clients[client]
	if held {
		delete(l.clients, client)
		l.forget(client)
	}
	l.mu.Unlock()
	if held {
		l.changed(client)
	}
}

// forget drops the merged catalogs and the cached languages of the client's scope. l.mu is held.
func (l *Languages) forget(client string) {
	delete(l.speaking, client)
	for key := range l.made {
		if strings.HasSuffix(key, "\x00"+client) {
			delete(l.made, key)
		}
	}
}

// changed raises a languages change for the client.
func (l *Languages) changed(client string) {
	l.changes.Load().Raise(hooks.Change{Topic: hooks.ChangedLanguages, IDs: []string{client}})
}

// fingerprint returns a digest of the catalogs, language names and texts b holds, so a client that carries the same catalogs again
// changes nothing.
func fingerprint(b *Bundle) string {
	digest := sha256.New()
	for _, id := range slices.Sorted(maps.Keys(b.catalogs)) {
		named := b.named[id]
		fmt.Fprintf(digest, "\x01%s\x00%s\x00%t", id, named.Endonym, named.RTL)
		catalog := b.catalogs[id]
		for _, key := range slices.Sorted(maps.Keys(catalog)) {
			entry := catalog[key]
			fmt.Fprintf(digest, "\x02%s\x00%s", key, entry.Text)
			for _, form := range entry.Named() {
				fmt.Fprintf(digest, "\x03%s\x00%s", lang.FormName(form), entry.Forms[form])
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(b.keys)) {
		fmt.Fprintf(digest, "\x04%s", key)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// formNames returns the catalog names of forms.
func formNames(forms []plural.Form) []string {
	names := make([]string, 0, len(forms))
	for _, form := range forms {
		names = append(names, lang.FormName(form))
	}
	return names
}

// readFolder loads per-language YAML catalogs from tree, recording invalid files as problems.
func readFolder(tree fs.FS, where lang.Text) layer {
	out := layer{catalogs: map[string]lang.Catalog{}, where: where}
	entries, err := fs.ReadDir(tree, ".")
	if err != nil {
		return out
	}
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == Domains:
		case entry.IsDir() && lang.Valid(name):
			files, _ := fs.ReadDir(tree, name)
			for _, file := range files {
				if !file.IsDir() && isYAML(file.Name()) {
					out.add(tree, path.Join(name, file.Name()), lang.Normalize(name), where)
				}
			}
		case !entry.IsDir() && isYAML(name) && lang.Valid(strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")):
			out.add(tree, name, lang.Normalize(strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")), where)
		}
	}
	return out
}

// isYAML reports whether name has a .yaml or .yml extension.
func isYAML(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

// add parses a single YAML catalog file, validates placeholders, and merges valid entries into id.
func (l *layer) add(tree fs.FS, file, id string, where lang.Text) {
	shown := lang.T("%s, in %s", file, where)
	data, err := fs.ReadFile(tree, file)
	if err != nil {
		l.problems = append(l.problems, Problem{Where: shown, Language: id, Text: lang.T("The file could not be read: %s", err)})
		return
	}
	catalog, err := lang.Parse(data)
	if err != nil {
		l.problems = append(l.problems, Problem{Where: shown, Language: id, Text: lang.T("The file is not a valid catalog: %s", err)})
		return
	}
	kept := l.catalogs[id]
	if kept == nil {
		kept = lang.Catalog{}
		l.catalogs[id] = kept
	}
	for key, entry := range catalog {
		if why, ok := agrees(key, entry); !ok {
			l.problems = append(l.problems, Problem{Where: shown, Language: id, Text: why})
			continue
		}
		if _, have := kept[key]; !have {
			kept[key] = entry
		}
	}
}

// agrees verifies that entry's format placeholders match the English key, skipping structural keys.
func agrees(key string, entry lang.Entry) (lang.Text, bool) {
	if structural(key) {
		return lang.Text{}, true
	}
	english, plural := English(key)
	if !entry.Plural() {
		if plural || !lang.Agree(english, entry.Text, 0, false) {
			return lang.T("Translation for %q has mismatched placeholders.", key), false
		}
		return lang.Text{}, true
	}
	if !plural {
		return lang.T("Non-plural key %q cannot have plural forms.", key), false
	}
	for form, words := range entry.Forms {
		if !lang.Agree(english, words, form, true) {
			return lang.T("Plural form %s of %q has mismatched placeholders.", lang.FormName(form), key), false
		}
	}
	return lang.Text{}, true
}

// English extracts the base English string from key and reports whether it is plural.
func English(key string) (string, bool) {
	english, _, context, plural := lang.Parts(key)
	if !plural && context == "" && structural(key) {
		return "", false
	}
	return english, plural
}

// structural reports whether key uses the kind:id:field structural naming format.
func structural(key string) bool {
	kind, rest, ok := strings.Cut(key, ":")
	if !ok || kind == "" || strings.ContainsFunc(kind, func(r rune) bool { return r < 'a' || r > 'z' }) {
		return false
	}
	cut := strings.LastIndexByte(rest, ':')
	return cut > 0 && cut < len(rest)-1 && !strings.ContainsAny(rest, " \n")
}

// Unformed returns plural catalog entries whose forms do not match the language's required CLDR integer forms.
func Unformed(id string, catalog lang.Catalog) map[string][]plural.Form {
	needed := lang.Needed(lang.Normalize(id))
	out := map[string][]plural.Form{}
	for key, entry := range catalog {
		if entry.Plural() && !slices.Equal(entry.Named(), needed) {
			out[key] = entry.Named()
		}
	}
	return out
}

// folder loads and caches YAML catalogs from dir, refreshing when files change.
func (l *Languages) folder(dir string, where lang.Text) layer {
	l.mu.Lock()
	kept := l.read[dir]
	l.mu.Unlock()
	if kept != nil && time.Since(kept.at) < fresh {
		return kept.layer
	}
	files := listing(dir)
	if kept != nil && kept.files == files {
		l.mu.Lock()
		kept.at = time.Now()
		l.mu.Unlock()
		return kept.layer
	}
	read := &readLayer{at: time.Now(), layer: layer{catalogs: map[string]lang.Catalog{}, where: where}}
	if files != "" {
		read.layer = readFolder(os.DirFS(dir), where)
	}
	read.files = files
	l.mu.Lock()
	l.read[dir] = read
	l.mu.Unlock()
	return read.layer
}

// listing returns a fingerprint of YAML file paths and modification states under dir.
func listing(dir string) string {
	var b strings.Builder
	settled := true
	filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() && at != dir && filepath.Dir(at) != dir {
			return filepath.SkipDir
		}
		if !entry.IsDir() && isYAML(entry.Name()) {
			if version, still := fsx.Settled(at); version != "" {
				b.WriteString(at + "\x00" + version + "\n")
				settled = settled && still
			}
		}
		return nil
	})
	if !settled {
		b.WriteString("\x03" + strconv.FormatInt(time.Now().UnixNano(), 10))
	}
	return b.String()
}

// Words contains loaded catalogs, validation problems, and a file fingerprint from a directory.
type Words struct {
	Catalogs map[string]lang.Catalog
	Problems []Problem
	Files    string
}

// ReadWords loads YAML catalogs and validation problems directly from dir.
func ReadWords(dir string, where lang.Text) Words {
	read := Words{Catalogs: map[string]lang.Catalog{}, Files: listing(dir)}
	if read.Files != "" {
		got := readFolder(os.DirFS(dir), where)
		read.Catalogs, read.Problems = got.catalogs, got.problems
	}
	return read
}

// Kept returns cached catalogs for dir; callers must not mutate the returned maps.
func (l *Languages) Kept(dir string, where lang.Text) Words {
	got := l.folder(dir, where)
	return Words{Catalogs: got.catalogs, Problems: got.problems, Files: got.files}
}

// own loads the active profile's custom locales directory.
func (l *Languages) own(cfg *config.Config) layer {
	return l.folder(filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder), lang.T("profile catalogs"))
}

// View is what one caller sees of the languages host: the catalogs icebath bundles, those of the program running the server, and the
// catalogs clients carry, which are those of every client for a call made for no client in particular, and else only those of the
// calling client.
type View struct {
	host *Languages
	// scope is every, or the name of the client whose catalogs the view covers
	scope string
}

// Of returns what a window of the named client sees: the catalogs that client carried and never those of another client. An empty name,
// of a window that declared none, sees the catalogs of every client, as the host's own methods do.
func (l *Languages) Of(client string) View {
	if client == "" {
		return View{host: l, scope: every}
	}
	return View{host: l, scope: client}
}

// bases returns the catalogs under the profile's: the configured override folder in place of the bundled catalogs, followed by those
// the program running the server and the clients of the view carry, or else the bundled catalogs merged with those.
func (v View) bases(cfg *config.Config) []layer {
	l := v.host
	if dir := strings.TrimSpace(cfg.GetString(languagesconfig.Folder)); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			out := []layer{l.folder(dir, lang.T("catalog folder %s", dir))}
			for _, carried := range l.carriedBy(v.scope) {
				out = append(out, carried.layer)
			}
			return out
		}
	}
	return []layer{l.bundled(v.scope).layer}
}

// Ids returns all available language IDs for cfg, with "en" first followed by sorted IDs.
func (v View) Ids(cfg *config.Config) []string {
	ids := map[string]bool{"en": true}
	for _, base := range v.bases(cfg) {
		for id := range base.catalogs {
			ids[id] = true
		}
	}
	for id := range v.host.own(cfg).catalogs {
		ids[id] = true
	}
	for _, pack := range v.host.Packs(cfg) {
		ids[lang.Normalize(pack.Language)] = true
	}
	delete(ids, "en")
	return append([]string{"en"}, slices.Sorted(maps.Keys(ids))...)
}

// Has reports whether id is available for cfg.
func (v View) Has(cfg *config.Config, id string) bool {
	return slices.Contains(v.Ids(cfg), id)
}

// Resolve matches value (an ID, name, or locale tag) against available languages for cfg.
func (v View) Resolve(cfg *config.Config, value string) (string, bool) {
	ids := v.Ids(cfg)
	return lang.Resolve(value, func(id string) bool { return slices.Contains(ids, id) })
}

// Language returns the cached *lang.Language for id with profile packs, custom catalogs, and bundled and carried fallbacks.
func (v View) Language(cfg *config.Config, id string) *lang.Language {
	id = lang.Normalize(id)
	layers := v.layered(cfg, id)
	key := cfg.Profile() + "\x00" + id + "\x00" + layers.scope
	l := v.host
	l.mu.Lock()
	defer l.mu.Unlock()
	if kept := l.made[key]; kept != nil && kept.of == layers.stamp {
		return kept.language
	}
	spoken := lang.English()
	if id != "en" || len(layers.layers) > 0 {
		spoken = lang.New(layers.known, layers.layers...)
	}
	l.made[key] = &made{language: spoken, of: layers.stamp}
	return spoken
}

// stack contains resolved catalog layers, source labels, and cache fingerprint for a language.
type stack struct {
	known   lang.Known
	layers  []lang.Catalog
	sources []lang.Text
	stamp   string
	// scope the layers were read for
	scope string
}

// layered collects catalog layers in precedence order (packs, profile catalogs, bases) across fallback tags.
func (v View) layered(cfg *config.Config, id string) stack {
	l := v.host
	scope := l.scoped(v.scope)
	packs := slices.Clone(l.Packs(cfg))
	slices.Reverse(packs)
	own, bases := l.own(cfg), View{host: l, scope: scope}.bases(cfg)
	out := stack{scope: scope}
	out.known, _ = lang.Describe(id)
	speaking := l.bundled(scope)
	// A client names a language it carries when icebath bundles no catalog of it, and packs set the endonym and text direction of a
	// language only when neither icebath nor a carried catalog has one.
	hosted := slices.ContainsFunc(lang.Bundled(), func(k lang.Known) bool { return k.ID == id }) || bundle().catalogs[id] != nil
	if named, ok := speaking.named[id]; ok && !hosted {
		out.known.Endonym, out.known.RTL = cmp.Or(named.Endonym, out.known.Endonym), named.RTL || out.known.RTL
	}
	builtin := hosted || speaking.catalogs[id] != nil
	var stamp strings.Builder
	for _, at := range lang.Fallbacks(id) {
		for _, pack := range packs {
			if lang.Normalize(pack.Language) != at {
				continue
			}
			out.layers, out.sources = append(out.layers, pack.Catalog), append(out.sources, pack.Source)
			stamp.WriteString(pack.Source.String() + "\x00" + pack.Version + "\x00")
			if at == id && !builtin {
				out.known.Endonym, out.known.RTL = cmp.Or(pack.Endonym, out.known.Endonym), pack.RTL || out.known.RTL
			}
		}
		if catalog := own.catalogs[at]; catalog != nil {
			out.layers, out.sources = append(out.layers, catalog), append(out.sources, own.where)
			stamp.WriteString("own " + at + "\x01")
		}
		for _, base := range bases {
			if catalog := base.catalogs[at]; catalog != nil {
				out.layers, out.sources = append(out.layers, catalog), append(out.sources, base.origins(at)...)
				stamp.WriteString("base " + at + "\x01")
			}
		}
	}
	out.sources = slices.CompactFunc(out.sources, func(a, b lang.Text) bool { return a.Key() == b.Key() && a.String() == b.String() })
	stamp.WriteString("\x02" + own.files)
	for _, base := range bases {
		stamp.WriteString("\x02" + base.files)
	}
	out.stamp = stamp.String() + "\x02" + speaking.files
	return out
}

// Entries merges all catalog layers for id in precedence order.
func (v View) Entries(cfg *config.Config, id string) lang.Catalog {
	merged := lang.Catalog{}
	for _, layer := range v.layered(cfg, lang.Normalize(id)).layers {
		for key, entry := range layer {
			if _, have := merged[key]; !have {
				merged[key] = entry
			}
		}
	}
	return merged
}

// Sources returns the user-facing source labels contributing to id.
func (v View) Sources(cfg *config.Config, id string) []lang.Text {
	return v.layered(cfg, lang.Normalize(id)).sources
}

// Chosen returns the configured language ID for cfg, or "" if unset or unavailable.
func (v View) Chosen(cfg *config.Config) string {
	id, ok := v.Resolve(cfg, cfg.GetString(languagesconfig.Use))
	if !ok {
		return ""
	}
	return id
}

// What chose the language a client window speaks, as Pick reports it.
const (
	// PickedOwn is the window's own choice.
	PickedOwn = "own"
	// PickedProfile is the language the profile's language setting names.
	PickedProfile = "profile"
	// PickedComputer is a language of the client's computer.
	PickedComputer = "computer"
	// PickedEnglish is English, when nothing else matched.
	PickedEnglish = "english"
)

// Pick returns the language a client window speaks and what chose it: own when it is a language of cfg, else the language cfg's
// language setting names, else the first of the client computer's languages cfg has, else English.
func (v View) Pick(cfg *config.Config, own string, computer []string) (string, string) {
	if id, ok := v.Resolve(cfg, own); ok {
		return id, PickedOwn
	}
	if id := v.Chosen(cfg); id != "" {
		return id, PickedProfile
	}
	for _, value := range computer {
		if id, ok := v.Resolve(cfg, value); ok {
			return id, PickedComputer
		}
	}
	return "en", PickedEnglish
}

// Reference returns the set of all known catalog keys: those of the bundled catalogs, the texts the program running the server and the
// clients of the view carry, and registered config text.
func (v View) Reference(cfg *config.Config) map[string]bool {
	texts := map[string]bool{}
	for key := range v.host.bundled(v.scope).keys {
		if !structural(key) {
			texts[key] = true
		}
	}
	for _, section := range cfg.Reading().Sections() {
		copied(texts, section.Title, section.About)
		for _, setting := range section.Settings {
			settingCopy(texts, setting)
		}
	}
	for _, group := range config.Groups() {
		copied(texts, group.Title)
	}
	delete(texts, "")
	return texts
}

// Said counts how many reference keys have translations in id for cfg.
func (v View) Said(cfg *config.Config, id string, reference map[string]bool) int {
	if id == "en" {
		return len(reference)
	}
	spoken, said := v.Language(cfg, id), 0
	for text := range reference {
		if spoken.Has(text) {
			said++
		}
	}
	return said
}

// Export writes untranslated reference keys for id to untranslated.yaml in the profile locales folder.
func (v View) Export(cfg *config.Config, id string) (string, int, error) {
	spoken := v.Language(cfg, id)
	var lacking []string
	for text := range v.Reference(cfg) {
		if !spoken.Has(text) {
			lacking = append(lacking, text)
		}
	}
	slices.Sort(lacking)
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder, id)
	file := filepath.Join(dir, "untranslated.yaml")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, lang.Errorf("The profile's catalog folder could not be created: %w", err)
	}
	var b strings.Builder
	b.WriteString("# Missing translations for " + known(id).English + ": fill in values below.\n")
	for _, text := range lacking {
		b.WriteString(quoted(text))
		if _, plural := English(text); plural {
			b.WriteString(":\n")
			for _, form := range lang.Needed(id) {
				b.WriteString("  " + lang.FormName(form) + ": \"\"\n")
			}
			continue
		}
		b.WriteString(": \"\"\n")
	}
	if err := os.WriteFile(file, []byte(b.String()), 0o600); err != nil {
		return "", 0, lang.Errorf("The texts to translate could not be written: %w", err)
	}
	return file, len(lacking), nil
}

// Ids returns all available language IDs for cfg, with "en" first followed by sorted IDs.
func (l *Languages) Ids(cfg *config.Config) []string { return l.Of("").Ids(cfg) }

// Has reports whether id is available for cfg.
func (l *Languages) Has(cfg *config.Config, id string) bool { return l.Of("").Has(cfg, id) }

// Resolve matches value (an ID, name, or locale tag) against available languages for cfg.
func (l *Languages) Resolve(cfg *config.Config, value string) (string, bool) {
	return l.Of("").Resolve(cfg, value)
}

// Language returns the cached *lang.Language for id with profile packs, custom catalogs, and bundled and carried fallbacks.
func (l *Languages) Language(cfg *config.Config, id string) *lang.Language {
	return l.Of("").Language(cfg, id)
}

// Entries merges all catalog layers for id in precedence order.
func (l *Languages) Entries(cfg *config.Config, id string) lang.Catalog {
	return l.Of("").Entries(cfg, id)
}

// Sources returns the user-facing source labels contributing to id.
func (l *Languages) Sources(cfg *config.Config, id string) []lang.Text {
	return l.Of("").Sources(cfg, id)
}

// Chosen returns the configured language ID for cfg, or "" if unset or unavailable.
func (l *Languages) Chosen(cfg *config.Config) string { return l.Of("").Chosen(cfg) }

// Reference returns the set of all known catalog keys from the bundled catalogs, the texts every program and client carries, and
// registered config text.
func (l *Languages) Reference(cfg *config.Config) map[string]bool { return l.Of("").Reference(cfg) }

// Said counts how many reference keys have translations in id for cfg.
func (l *Languages) Said(cfg *config.Config, id string, reference map[string]bool) int {
	return l.Of("").Said(cfg, id, reference)
}

// Export writes untranslated reference keys for id to untranslated.yaml in the profile locales folder.
func (l *Languages) Export(cfg *config.Config, id string) (string, int, error) {
	return l.Of("").Export(cfg, id)
}

// For selects the active Language for cfg using the configured choice, told hints, system locale, or English.
func (l *Languages) For(cfg *config.Config, told ...string) *lang.Language {
	if id := l.Chosen(cfg); id != "" {
		return l.Language(cfg, id)
	}
	for _, value := range append(told, Computer()) {
		if id, ok := l.Resolve(cfg, value); ok {
			return l.Language(cfg, id)
		}
	}
	return l.Language(cfg, "en")
}

// Asked resolves a Language for a profile and optional client-requested language ID.
func (l *Languages) Asked(profile, named string) *lang.Language {
	cfg := l.config.In(profile)
	if !l.config.Exists(cfg.Profile()) && profile != "" {
		cfg = l.config
	}
	if named != "" {
		if id, ok := l.Resolve(cfg, named); ok {
			return l.Language(cfg, id)
		}
	}
	return l.For(cfg)
}

// Accepting selects a Language matching an HTTP Accept-Language header after cfg's configured choice.
func (l *Languages) Accepting(cfg *config.Config, accept string) *lang.Language {
	tags, _, err := language.ParseAcceptLanguage(accept)
	if err != nil {
		return l.For(cfg)
	}
	told := make([]string, 0, len(tags))
	for _, tag := range tags {
		told = append(told, tag.String())
	}
	return l.For(cfg, told...)
}

// options returns config selector options for all languages available in cfg.
func (l *Languages) options(values *config.Config) []config.Option {
	var options []config.Option
	for _, id := range l.Ids(values) {
		known, _ := lang.Describe(id)
		options = append(options, config.Option{Value: id, Title: known.Endonym, About: known.English})
	}
	return options
}

// Folders returns user-writable catalog directories for cfg.
func (l *Languages) Folders(cfg *config.Config) []string {
	folders := []string{filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder)}
	if dir := strings.TrimSpace(cfg.GetString(languagesconfig.Folder)); dir != "" {
		folders = append(folders, dir)
	}
	return folders
}

// Problems returns parse, placeholder, and unused-key errors across profile, base, carried and extension catalogs.
func (l *Languages) Problems(cfg *config.Config) []Problem {
	view := l.Of("")
	own, bases := l.own(cfg), view.bases(cfg)
	read := append([]layer{own}, bases...)
	var problems []Problem
	for _, each := range read {
		problems = append(problems, each.problems...)
	}
	reference := view.Reference(cfg)
	for _, each := range read {
		for id, catalog := range each.catalogs {
			problems = append(problems, orphans(reference, catalog, each.where, id)...)
		}
	}
	for _, pack := range l.Packs(cfg) {
		id := lang.Normalize(pack.Language)
		if !lang.Valid(id) {
			problems = append(problems, Problem{Where: pack.Source, Language: pack.Language,
				Text: lang.T("%q is not a language id, so the pack is skipped.", pack.Language)})
			continue
		}
		for key, entry := range pack.Catalog {
			if why, ok := agrees(key, entry); !ok {
				problems = append(problems, Problem{Where: pack.Source, Language: id, Text: why})
			}
		}
		problems = append(problems, orphans(reference, pack.Catalog, pack.Source, id)...)
	}
	return problems
}

// orphans reports catalog keys that match no text icebath says and no text a client that carries catalogs now says.
func orphans(reference map[string]bool, catalog lang.Catalog, where lang.Text, id string) []Problem {
	var named []string
	for key := range catalog {
		if !reference[key] && !structural(key) {
			named = append(named, key)
		}
	}
	if len(named) == 0 {
		return nil
	}
	slices.Sort(named)
	return []Problem{{Where: where, Language: id, Text: lang.N(len(named),
		"%[1]d text is said neither by icebath nor by a client that carries catalogs now: %[2]q.",
		"%[1]d texts are said neither by icebath nor by a client that carries catalogs now, such as %[2]q.", len(named), named[0])}}
}

// settingCopy adds a setting's translatable strings and nested option/entry labels to texts.
func settingCopy(texts map[string]bool, setting config.Setting) {
	copied(texts, setting.Title, setting.About, setting.Help)
	if setting.Options != nil && setting.OptionsOf == nil {
		for _, option := range setting.Options() {
			copied(texts, option.Title, option.About)
		}
	}
	if setting.Entry != nil {
		copied(texts, setting.Entry.Noun, setting.Entry.Name)
		for _, field := range setting.Entry.Fields {
			settingCopy(texts, field)
		}
	}
}

// copied inserts non-empty strings into texts.
func copied(texts map[string]bool, words ...string) {
	for _, text := range words {
		texts[text] = true
	}
}

// known looks up metadata for a language ID.
func known(id string) lang.Known {
	described, _ := lang.Describe(id)
	return described
}

// quoted formats text as a valid YAML 1.2 double-quoted scalar, escaping line breaks and control characters.
func quoted(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			fmt.Fprintf(&b, `\x%02x`, r)
		case r == 0x2028 || r == 0x2029 || r == 0xfeff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
