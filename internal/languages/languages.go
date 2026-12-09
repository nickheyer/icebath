// Package languages is the host for the languages icebath speaks to people in. It reads the catalogs bundled with it and those a frontend
// linked into the program carries, each profile's own catalogs and the language packs its extensions bring, and it picks the language a
// profile, a window, a request and a session speak
package languages

import (
	"cmp"
	"embed"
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

// The host's catalogs: a folder of domain files for each language, beside the domains file
//
//go:embed locales
var bundledFiles embed.FS

// Folder name for catalogs. A profile keeps its own catalogs in it, and the host and each frontend keep their bundled catalogs in it,
// with a folder of YAML files or one YAML file for each language
const Folder = "locales"

// File beside the bundled catalogs that gives the domain file for each source folder. Reading catalogs skips it
const Domains = "domains.yaml"

// Words an extension's language pack brings for one language. For a language icebath speaks, a pack only adds words for texts the bundled
// catalogs lack: a registrant leaves out each text Replaces reports, so no pack changes what icebath itself says in a language it speaks
type Pack struct {
	// Language id, a bundled language or a new one
	Language string
	// The name a new language calls itself, and whether it is written right to left. A bundled language keeps its own
	Endonym string
	RTL     bool
	// Where the words come from, for a user to read, such as the extension's name
	Source  lang.Text
	Catalog lang.Catalog
	// A fingerprint for the files the words come from, which changes when they change, so a language made with the pack is made again
	Version string
}

type Registrant interface {
	// Language packs for the profile in the settings, read quickly. A registrant that only carries words, such as a frontend, returns nil
	Packs(cfg *config.Config) []Pack
}

// A registrant with packs fixed at registration
type Packs []Pack

func (p Packs) Packs(*config.Config) []Pack { return p }

// A registrant that carries icebath's own words. A frontend linked into the program carries its words for the texts it shows this way,
// and they join the host's bundled catalogs
type Carrier interface {
	Carried() *Bundle
}

type Registry struct {
	registrants []Registrant
	// Languages host the registry belongs to, set once it is registered with the host or made by it
	host *Languages
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Every registrant's packs for the profile in the settings, in registration order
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

// Every registrant, with the registrants in nested registries in their place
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

// Bundles the registrants carry, in registration order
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

// The bundles icebath speaks by. With a host, that is the host's bundled catalogs merged with the catalogs every frontend registered with
// the host carries. A registry that has no host gives the host's own bundle and then each frontend's bundle registered with it
func (r *Registry) bundles() []*Bundle {
	if r.host != nil {
		return []*Bundle{r.host.bundled()}
	}
	return append([]*Bundle{bundle()}, r.carried()...)
}

// Whether icebath speaks the language by its own words: the language, or a tag it falls back to, has catalogs bundled with the host or
// carried by a registered frontend. English always
func (r *Registry) Speaks(id string) bool {
	bundles := r.bundles()
	return slices.ContainsFunc(lang.Fallbacks(lang.Normalize(id)), func(at string) bool {
		return at == "en" || slices.ContainsFunc(bundles, func(b *Bundle) bool { return b.catalogs[at] != nil })
	})
}

// Whether words a pack brings for the text under the key would replace icebath's own in the language: icebath speaks the language and
// carries words for the text in some language. A pack leaves such words out, so no pack changes what icebath says in a language it speaks,
// approval prompts included, nor in a language that falls back to a language it speaks and that a computer could pick on its own
func (r *Registry) Replaces(id, key string) bool {
	return r.Speaks(id) && slices.ContainsFunc(r.bundles(), func(b *Bundle) bool { return b.keys[key] })
}

// The catalogs a program carries for the texts it says, read from its locales folder: a folder of domain files for each language. The host
// carries a bundle, and so can each frontend linked into the program, for the texts it shows
type Bundle struct {
	layer
	// Every key in every language: the texts the bundle has words for
	keys map[string]bool
}

// Reads the bundle in a file system's locales folder. A file that fails to parse becomes a problem in the bundle and is left out
func ReadBundle(files fs.FS) *Bundle {
	where := lang.T("the catalogs icebath carries")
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

// The bundle's catalogs for the language and each tag it falls back to, in that order
func (b *Bundle) Layers(id string) []lang.Catalog {
	var layers []lang.Catalog
	for _, at := range lang.Fallbacks(lang.Normalize(id)) {
		if catalog := b.catalogs[at]; catalog != nil {
			layers = append(layers, catalog)
		}
	}
	return layers
}

// The bundles merged into one. For a key that two bundles have, the first bundle's words win. Merging several bundles gives a fingerprint
// that counts them, so a language made before a frontend registered is made again
func merged(bundles []*Bundle) *Bundle {
	if len(bundles) == 1 {
		return bundles[0]
	}
	out := &Bundle{layer: layer{catalogs: map[string]lang.Catalog{}, where: lang.T("the catalogs icebath carries"),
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

// The host's own bundle, read once
var bundle = sync.OnceValue(func() *Bundle { return ReadBundle(bundledFiles) })

// A language by its id, from the host's bundle and the frontends' bundles given. A window speaks it until its server answers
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
		return lang.English
	}
	return lang.New(known, layers...)
}

// Whether the host's bundle or a frontend's bundle given has catalogs for the language. English always
func Carries(id string, frontends ...*Bundle) bool {
	id = lang.Normalize(id)
	return id == "en" || bundle().catalogs[id] != nil || slices.ContainsFunc(frontends, func(b *Bundle) bool { return b.catalogs[id] != nil })
}

type Languages struct {
	Registry
	config *config.Config
	mu     sync.Mutex
	// Languages made so far by profile and id, each with the fingerprint for its layers. A language is made again once that changes
	made map[string]*made
	// Layers read from a profile's own catalogs and from the catalog folder, by folder, read again at most every few seconds
	read map[string]*readLayer
	// The bundle icebath speaks by, and the count of frontends in it
	speaking  *Bundle
	frontends int
}

// Words in one layer for every language, the problems found in them, and the names and versions for their files
type layer struct {
	catalogs map[string]lang.Catalog
	problems []Problem
	files    string
	// Where the catalogs are, for a user to read
	where lang.Text
}

// A layer read from a folder, and when it was read
type readLayer struct {
	layer
	at time.Time
}

// A language made for a profile, and the fingerprint for the layers it was made from
type made struct {
	language *lang.Language
	of       string
}

// A problem in a catalog, which the doctor reports: where it is and what is wrong
type Problem struct {
	// Where the catalog is, a file or a pack's source
	Where lang.Text
	// Language id the catalog is for
	Language string
	Text     lang.Text
}

// How long a profile's own catalog folder counts as read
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

// Adds a registrant. A registry nested in the host reaches the host through Host
func (l *Languages) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = l
	}
	l.Registry.Register(registrant)
}

// The bundle icebath speaks by: the host's bundled catalogs merged with the catalogs every registered frontend carries, merged again when
// another frontend registers
func (l *Languages) bundled() *Bundle {
	frontends := l.Registry.carried()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.speaking == nil || l.frontends != len(frontends) {
		l.speaking, l.frontends = merged(append([]*Bundle{bundle()}, frontends...)), len(frontends)
	}
	return l.speaking
}

// Catalogs in a file tree, with a folder of YAML files for each language or one YAML file named for the language. A file that fails to
// parse becomes a problem in the layer and is left out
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

// Whether a file is a YAML file by its name
func isYAML(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

// Adds the words in one file to the language. A file that fails to parse, and words with format verbs unlike the verbs in their English,
// are noted as problems and left out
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

// Whether the words under the key take the same arguments as its English, and why not when they differ. Words under a structural name are
// taken unchecked, since the registry gives their English
func agrees(key string, entry lang.Entry) (lang.Text, bool) {
	if structural(key) {
		return lang.Text{}, true
	}
	english, plural := English(key)
	if !entry.Plural() {
		if plural || !lang.Agree(english, entry.Text, 0, false) {
			return lang.T("The words for %q take other placeholders than its English.", key), false
		}
		return lang.Text{}, true
	}
	if !plural {
		return lang.T("%q is not a counted text, but its entry has plural forms.", key), false
	}
	for form, words := range entry.Forms {
		if !lang.Agree(english, words, form, true) {
			return lang.T("The %s form of %q takes other placeholders than its English.", lang.FormName(form), key), false
		}
	}
	return lang.Text{}, true
}

// Returns the English format under a key, the other form for a plural, and whether it is a plural. lang.Parts reads the key: its English,
// the one and the other form apart by lang.PluralMark, or the English and its context in the context marks. A structural name gives an
// empty English
func English(key string) (string, bool) {
	english, _, context, plural := lang.Parts(key)
	if !plural && context == "" && structural(key) {
		return "", false
	}
	return english, plural
}

// Whether a key is a structural name, kind:id:field, rather than English
func structural(key string) bool {
	kind, rest, ok := strings.Cut(key, ":")
	if !ok || kind == "" || strings.ContainsFunc(kind, func(r rune) bool { return r < 'a' || r > 'z' }) {
		return false
	}
	cut := strings.LastIndexByte(rest, ':')
	return cut > 0 && cut < len(rest)-1 && !strings.ContainsAny(rest, " \n")
}

// Plural entries in a language's catalog with forms other than exactly the forms its CLDR rules use for whole numbers, the rule bundled
// catalogs keep. It maps each key to the forms the entry has, and is empty when every entry keeps the rule. lang.Needed gives the forms
// a language needs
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

// Catalogs from a profile's own folder, or from the catalog folder its settings give in place of the bundled catalogs. They are read again
// once their files change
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

// Names and versions for the YAML files in a catalog folder and in the folders right below it (fsx.Settled). Empty when the folder is
// missing. A change right after another may keep a file's version, so while a file changed a moment ago the fingerprint ends in the time of the
// look. Two looks in that moment then never count as the same files, and the files are read again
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

// Words in a catalog folder laid out like a profile's catalogs, such as a language pack: catalogs by language, the problems left out, and
// a fingerprint for the names and versions of its files, which changes when they change
type Words struct {
	Catalogs map[string]lang.Catalog
	Problems []Problem
	Files    string
}

// Reads the words in a catalog folder from its current files. The where text gives the folder's place for a user to read
func ReadWords(dir string, where lang.Text) Words {
	read := Words{Catalogs: map[string]lang.Catalog{}, Files: listing(dir)}
	if read.Files != "" {
		got := readFolder(os.DirFS(dir), where)
		read.Catalogs, read.Problems = got.catalogs, got.problems
	}
	return read
}

// Words in a catalog folder from the host's cache, read again once its files change and at most every few seconds. The catalogs belong to
// the host, so a caller copies them before changing them
func (l *Languages) Kept(dir string, where lang.Text) Words {
	got := l.folder(dir, where)
	return Words{Catalogs: got.catalogs, Problems: got.problems, Files: got.files}
}

// The profile's own catalogs
func (l *Languages) own(cfg *config.Config) layer {
	return l.folder(filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder), lang.T("the profile's own catalogs"))
}

// Catalogs in place of the bundled catalogs: the catalog folder in the settings when it is a folder, otherwise the bundle icebath speaks by
func (l *Languages) base(cfg *config.Config) layer {
	if dir := strings.TrimSpace(cfg.GetString(languagesconfig.Folder)); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return l.folder(dir, lang.T("the catalog folder %s", dir))
		}
	}
	return l.bundled().layer
}

// Ids for the languages a profile has, sorted with English first: English, the bundled languages, and every language its own catalogs and
// its packs bring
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

// Whether the profile has the language
func (l *Languages) Has(cfg *config.Config, id string) bool {
	return slices.Contains(l.Ids(cfg), id)
}

// Returns the profile's language for a value: an id, a name, a tag or a locale, and false when the profile has no such language
func (l *Languages) Resolve(cfg *config.Config, value string) (string, bool) {
	ids := l.Ids(cfg)
	return lang.Resolve(value, func(id string) bool { return slices.Contains(ids, id) })
}

// Returns a language by its id, spoken for the profile: words from its packs, its own catalogs and the bundled catalogs, for the id and
// each tag it falls back to, then the English at the call sites
func (l *Languages) Language(cfg *config.Config, id string) *lang.Language {
	id = lang.Normalize(id)
	layers := l.layered(cfg, id)
	key := cfg.Profile() + "\x00" + id
	l.mu.Lock()
	defer l.mu.Unlock()
	if kept := l.made[key]; kept != nil && kept.of == layers.stamp {
		return kept.language
	}
	spoken := lang.English
	if id != "en" || len(layers.layers) > 0 {
		spoken = lang.New(layers.known, layers.layers...)
	}
	l.made[key] = &made{language: spoken, of: layers.stamp}
	return spoken
}

// The layers for a profile's language, first wins: the language itself, the layers, where each layer's words come from for a user to
// read, and a fingerprint for the layers' sources
type stack struct {
	known   lang.Known
	layers  []lang.Catalog
	sources []lang.Text
	stamp   string
}

// Stacks the layers for a language by its id: the profile's packs, its own catalogs and the bundled catalogs or the catalog folder, for
// the id and each tag it falls back to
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

// Every entry for the profile's language from all its layers, with the first layer winning. A window speaks the language with them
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

// Where the words for the profile's language come from, for a user to read
func (l *Languages) Sources(cfg *config.Config, id string) []lang.Text {
	return l.layered(cfg, lang.Normalize(id)).sources
}

// Chosen returns the profile's language, or "" when none is set or the language is gone.
func (l *Languages) Chosen(cfg *config.Config) string {
	id, ok := l.Resolve(cfg, cfg.GetString(languagesconfig.Use))
	if !ok {
		return ""
	}
	return id
}

// Returns the language a profile speaks to a person: the language it chose, otherwise the first language told about the user that the
// profile has, such as a chat app's language for its user or a language a program accepts, otherwise this computer's language, otherwise
// English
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

// Returns the language a window's request speaks: the language the window gives, which it resolved itself, otherwise the language its
// profile speaks. A window without a profile works on the profile in use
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

// Returns the language an HTTP API request speaks, from the languages the program accepts in its order of preference, after the profile's
// own choice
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

// Languages the setting can choose, each listed by its own name and its English name
func (l *Languages) options(values *config.Config) []config.Option {
	var options []config.Option
	for _, id := range l.Ids(values) {
		known, _ := lang.Describe(id)
		options = append(options, config.Option{Value: id, Title: known.Endonym, About: known.English})
	}
	return options
}

// Catalog folders a user writes for the profile: its own folder, and the catalog folder in its settings
func (l *Languages) Folders(cfg *config.Config) []string {
	folders := []string{filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder)}
	if dir := strings.TrimSpace(cfg.GetString(languagesconfig.Folder)); dir != "" {
		folders = append(folders, dir)
	}
	return folders
}

// Problems in the profile's catalogs: its own catalogs, the catalog folder or the bundled catalogs, and the packs. A file may fail to
// parse, words may have format verbs unlike the verbs in their English, and a text may match nothing icebath says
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

// The problem with a catalog's texts that match nothing icebath says, nil when every text matches something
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

// Every text icebath says that the profile knows about: each key in every language icebath speaks by, and the copy for the profile's
// settings by its English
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

// Adds a setting's copy and the copy for its entries' fields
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

// Adds the texts to the set
func copied(texts map[string]bool, words ...string) {
	for _, text := range words {
		texts[text] = true
	}
}

// Counts the reference texts the profile's language says in its own words. English says every text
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

// Writes each text the profile's language lacks, with empty words, into the profile's own catalog folder for a translator to fill in.
// Returns the file and its count of texts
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
	b.WriteString("# Texts " + known(id).English + " lacks: write each one's words after it, and icebath says them from then on\n")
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

// The language for an id
func known(id string) lang.Known {
	described, _ := lang.Describe(id)
	return described
}

// Text as a double quoted YAML string
func quoted(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
