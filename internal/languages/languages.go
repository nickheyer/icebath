// Package languages manages bundled, frontend, profile, and extension translation catalogs
// and resolves the active language for profiles, windows, requests, and sessions.
package languages

import (
	"cmp"
	"embed"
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
	"time"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"

	"github.com/nickheyer/icebath/v2/internal/config"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/lang"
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
	// Display name (endonym) and text direction for custom languages; ignored for bundled languages.
	Endonym string
	RTL     bool
	// User-facing source label, such as the extension name.
	Source  lang.Text
	Catalog lang.Catalog
	// Version fingerprint used to invalidate cached language instances when source files change.
	Version string
}

type Registrant interface {
	// Packs returns extension language packs for cfg, or nil if the registrant only provides a Bundle.
	Packs(cfg *config.Config) []Pack
}

// Packs is a static Registrant slice.
type Packs []Pack

func (p Packs) Packs(*config.Config) []Pack { return p }

// Carrier is implemented by frontends that bundle built-in translations with the binary.
type Carrier interface {
	Carried() *Bundle
}

// Carrying returns a registrant that carries the catalogs bundled in files, a filesystem holding a locales folder.
func Carrying(files fs.FS) Registrant {
	return carrying{bundle: ReadBundle(files)}
}

type carrying struct {
	bundle *Bundle
}

func (carrying) Packs(*config.Config) []Pack { return nil }
func (c carrying) Carried() *Bundle          { return c.bundle }

type Registry struct {
	registrants []Registrant
	// Parent Languages instance set upon registration.
	host *Languages
}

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

// bundles returns the merged host+frontend bundle if attached to a host, or the unmerged bundles otherwise.
func (r *Registry) bundles() []*Bundle {
	if r.host != nil {
		return []*Bundle{r.host.bundled()}
	}
	return append([]*Bundle{bundle()}, r.carried()...)
}

// Speaks reports whether id (or one of its fallback tags) has built-in host or frontend translations, or is English.
func (r *Registry) Speaks(id string) bool {
	bundles := r.bundles()
	return slices.ContainsFunc(lang.Fallbacks(lang.Normalize(id)), func(at string) bool {
		return at == "en" || slices.ContainsFunc(bundles, func(b *Bundle) bool { return b.catalogs[at] != nil })
	})
}

// Replaces reports whether an extension pack entry for id and key would override a built-in icebath translation.
func (r *Registry) Replaces(id, key string) bool {
	return r.Speaks(id) && slices.ContainsFunc(r.bundles(), func(b *Bundle) bool { return b.keys[key] })
}

// Bundle contains embedded translation catalogs loaded from a locales directory.
type Bundle struct {
	layer
	// All catalog keys present in any language of this bundle.
	keys map[string]bool
}

// ReadBundle loads translation catalogs from the locales directory of files, recording any parse errors as problems.
func ReadBundle(files fs.FS) *Bundle {
	where := lang.T("bundled icebath catalogs")
	b := &Bundle{keys: map[string]bool{}}
	tree, err := fs.Sub(files, Folder)
	if err != nil {
		b.layer = layer{catalogs: map[string]lang.Catalog{}, where: where,
			problems: []Problem{{Where: where, Text: lang.T("The file could not be read: %s", err)}}}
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

// merged combines multiple bundles into one, keeping the first bundle's entry on key collisions.
func merged(bundles []*Bundle) *Bundle {
	if len(bundles) == 1 {
		return bundles[0]
	}
	out := &Bundle{layer: layer{catalogs: map[string]lang.Catalog{}, where: lang.T("bundled icebath catalogs"),
		files: "\x04" + strconv.Itoa(len(bundles))}, keys: map[string]bool{}}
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
		}
		for key := range b.keys {
			out.keys[key] = true
		}
	}
	return out
}

// bundle lazily loads the embedded host catalog bundle.
var bundle = sync.OnceValue(func() *Bundle { return ReadBundle(bundledFiles) })

// Carried returns a Language built from the host and given frontend bundles for id.
func Carried(id string, frontends ...*Bundle) *lang.Language {
	id = lang.Normalize(id)
	known, _ := lang.Describe(id)
	bundles := append([]*Bundle{bundle()}, frontends...)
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

// Carries reports whether id is English or has a catalog in the host or given frontend bundles.
func Carries(id string, frontends ...*Bundle) bool {
	id = lang.Normalize(id)
	return id == "en" || bundle().catalogs[id] != nil || slices.ContainsFunc(frontends, func(b *Bundle) bool { return b.catalogs[id] != nil })
}

type Languages struct {
	Registry
	config *config.Config
	mu     sync.Mutex
	// Cached Language instances keyed by profile and ID, invalidated when layer fingerprints change.
	made map[string]*made
	// Cached directory layers keyed by path, refreshed after the cache TTL.
	read map[string]*readLayer
	// Merged built-in bundle and the count of included frontend bundles.
	speaking  *Bundle
	frontends int
}

// layer stores parsed catalogs, validation problems, and file fingerprints for a single catalog source.
type layer struct {
	catalogs map[string]lang.Catalog
	problems []Problem
	files    string
	// User-facing description of the catalog source.
	where lang.Text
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

func New(cfg *config.Config) *Languages {
	l := &Languages{config: cfg, made: map[string]*made{}, read: map[string]*readLayer{}}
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

// bundled returns the merged host and frontend bundle, rebuilding if new frontends registered.
func (l *Languages) bundled() *Bundle {
	frontends := l.Registry.carried()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.speaking == nil || l.frontends != len(frontends) {
		l.speaking, l.frontends = merged(append([]*Bundle{bundle()}, frontends...)), len(frontends)
	}
	return l.speaking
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

// base returns the configured override catalog folder if valid, or the bundled catalogs.
func (l *Languages) base(cfg *config.Config) layer {
	if dir := strings.TrimSpace(cfg.GetString(languagesconfig.Folder)); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return l.folder(dir, lang.T("catalog folder %s", dir))
		}
	}
	return l.bundled().layer
}

// Ids returns all available language IDs for cfg, with "en" first followed by sorted IDs.
func (l *Languages) Ids(cfg *config.Config) []string {
	ids := map[string]bool{"en": true}
	for id := range l.base(cfg).catalogs {
		ids[id] = true
	}
	for id := range l.own(cfg).catalogs {
		ids[id] = true
	}
	for _, pack := range l.Packs(cfg) {
		ids[lang.Normalize(pack.Language)] = true
	}
	delete(ids, "en")
	return append([]string{"en"}, slices.Sorted(maps.Keys(ids))...)
}

// Has reports whether id is available for cfg.
func (l *Languages) Has(cfg *config.Config, id string) bool {
	return slices.Contains(l.Ids(cfg), id)
}

// Resolve matches value (an ID, name, or locale tag) against available languages for cfg.
func (l *Languages) Resolve(cfg *config.Config, value string) (string, bool) {
	ids := l.Ids(cfg)
	return lang.Resolve(value, func(id string) bool { return slices.Contains(ids, id) })
}

// Language returns the cached *lang.Language for id with profile packs, custom catalogs, and bundled fallbacks.
func (l *Languages) Language(cfg *config.Config, id string) *lang.Language {
	id = lang.Normalize(id)
	layers := l.layered(cfg, id)
	key := cfg.Profile() + "\x00" + id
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
}

// layered collects catalog layers in precedence order (packs, profile catalogs, base) across fallback tags.
func (l *Languages) layered(cfg *config.Config, id string) stack {
	packs := slices.Clone(l.Packs(cfg))
	slices.Reverse(packs)
	own, base := l.own(cfg), l.base(cfg)
	out := stack{}
	out.known, _ = lang.Describe(id)
	carried := slices.ContainsFunc(lang.Bundled(), func(k lang.Known) bool { return k.ID == id })
	var stamp strings.Builder
	for _, at := range lang.Fallbacks(id) {
		for _, pack := range packs {
			if lang.Normalize(pack.Language) != at {
				continue
			}
			out.layers, out.sources = append(out.layers, pack.Catalog), append(out.sources, pack.Source)
			stamp.WriteString(pack.Source.String() + "\x00" + pack.Version + "\x00")
			if at == id && !carried {
				out.known.Endonym, out.known.RTL = cmp.Or(pack.Endonym, out.known.Endonym), pack.RTL || out.known.RTL
			}
		}
		if catalog := own.catalogs[at]; catalog != nil {
			out.layers, out.sources = append(out.layers, catalog), append(out.sources, own.where)
			stamp.WriteString("own " + at + "\x01")
		}
		if catalog := base.catalogs[at]; catalog != nil {
			out.layers, out.sources = append(out.layers, catalog), append(out.sources, base.where)
			stamp.WriteString("base " + at + "\x01")
		}
	}
	out.sources = slices.CompactFunc(out.sources, func(a, b lang.Text) bool { return a.Key() == b.Key() && a.String() == b.String() })
	out.stamp = stamp.String() + "\x02" + own.files + "\x02" + base.files
	return out
}

// Entries merges all catalog layers for id in precedence order.
func (l *Languages) Entries(cfg *config.Config, id string) lang.Catalog {
	merged := lang.Catalog{}
	for _, layer := range l.layered(cfg, lang.Normalize(id)).layers {
		for key, entry := range layer {
			if _, have := merged[key]; !have {
				merged[key] = entry
			}
		}
	}
	return merged
}

// Sources returns the user-facing source labels contributing to id.
func (l *Languages) Sources(cfg *config.Config, id string) []lang.Text {
	return l.layered(cfg, lang.Normalize(id)).sources
}

// Chosen returns the configured language ID for cfg, or "" if unset or unavailable.
func (l *Languages) Chosen(cfg *config.Config) string {
	id, ok := l.Resolve(cfg, cfg.GetString(languagesconfig.Use))
	if !ok {
		return ""
	}
	return id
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

// Problems returns parse, placeholder, and unused-key errors across profile, base, and extension catalogs.
func (l *Languages) Problems(cfg *config.Config) []Problem {
	own, base := l.own(cfg), l.base(cfg)
	problems := slices.Concat(own.problems, base.problems)
	reference := l.Reference(cfg)
	for _, read := range []layer{own, base} {
		for id, catalog := range read.catalogs {
			problems = append(problems, orphans(reference, catalog, read.where, id)...)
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

// orphans reports catalog keys that do not match any known icebath string.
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
	return []Problem{{Where: where, Language: id, Text: lang.N(len(named), "%[1]d text is not an icebath message: %[2]q.",
		"%[1]d texts are not icebath messages, such as %[2]q.", len(named), named[0])}}
}

// Reference returns the set of all known catalog keys from bundled catalogs and registered config text.
func (l *Languages) Reference(cfg *config.Config) map[string]bool {
	texts := map[string]bool{}
	for _, catalog := range l.bundled().catalogs {
		for key := range catalog {
			if !structural(key) {
				texts[key] = true
			}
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

// Said counts how many reference keys have translations in id for cfg.
func (l *Languages) Said(cfg *config.Config, id string, reference map[string]bool) int {
	if id == "en" {
		return len(reference)
	}
	spoken, said := l.Language(cfg, id), 0
	for text := range reference {
		if spoken.Has(text) {
			said++
		}
	}
	return said
}

// Export writes untranslated reference keys for id to untranslated.yaml in the profile locales folder.
func (l *Languages) Export(cfg *config.Config, id string) (string, int, error) {
	spoken := l.Language(cfg, id)
	var lacking []string
	for text := range l.Reference(cfg) {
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
