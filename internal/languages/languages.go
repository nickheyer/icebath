// Package languages is the host of the languages icebath speaks to people in: the catalogs bundled with it, each profile's own and the
// language packs of its extensions, and which language a profile, a window, a request and a session speak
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

// Catalogs bundled with icebath, a folder of domain files for each language, and the domains of the folders of the tree
//
//go:embed locales
var bundledFiles embed.FS

// Folder of a profile, and of a catalog folder, that holds a person's own catalogs: a folder of YAML files or one YAML file per language
const Folder = "locales"

// File of the bundled catalogs that names the domain file of each folder of the tree, and the folders whose texts are all messages
const Domains = "domains.yaml"

// Words a language pack of an extension brings for a language. For a language Speaks, the pack holds words for texts icebath carries none
// for alone: a registrant leaves out what Replaces says, so no pack changes what icebath itself says in a language it speaks
type Pack struct {
	// Id of the language, one of the bundled ones or a new one
	Language string
	// What a new language calls itself and whether it is written right to left; the bundled ones keep their own
	Endonym string
	RTL     bool
	// What brought it, as a person reads it, such as the extension of its name
	Source  lang.Text
	Catalog lang.Catalog
	// Fingerprint of what its words were read from, which changes once they do, so a language made with it is made again
	Version string
}

type Registrant interface {
	// Language packs of the profile of the settings, read quickly
	Packs(cfg *config.Config) []Pack
}

// A registrant whose packs are fixed once registered
type Packs []Pack

func (p Packs) Packs(*config.Config) []Pack { return p }

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Languages
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Every pack of the profile of the settings, in the order they were registered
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

// Bundled catalogs by language, merged from their domain files, with what was wrong in them; read once
var bundled = sync.OnceValue(func() layer {
	sub, err := fs.Sub(bundledFiles, Folder)
	if err != nil {
		return layer{catalogs: map[string]lang.Catalog{}}
	}
	return readFolder(sub, lang.T("the catalogs icebath carries"))
})

// The language of the id as icebath carries it, from the bundled catalogs alone: what a window speaks before its server tells it more
func Carried(id string) *lang.Language {
	id = lang.Normalize(id)
	known, _ := lang.Describe(id)
	var layers []lang.Catalog
	for _, at := range lang.Fallbacks(id) {
		if catalog := bundled().catalogs[at]; catalog != nil {
			layers = append(layers, catalog)
		}
	}
	if len(layers) == 0 && id == "en" {
		return lang.English
	}
	return lang.New(known, layers...)
}

// Whether icebath carries catalogs of the language, English always
func Carries(id string) bool {
	return id == "en" || bundled().catalogs[lang.Normalize(id)] != nil
}

type Languages struct {
	Registry
	config *config.Config
	mu     sync.Mutex
	// Languages made so far by profile and id, with what they were made of, made again once that changed
	made map[string]*made
	// Layers of the profile's own catalogs and of the catalog folder by their folder, read again at most every few seconds
	read map[string]*readLayer
}

// The words of one layer of every language, what was wrong in them, and the names and versions of the files they were read from
type layer struct {
	catalogs map[string]lang.Catalog
	problems []Problem
	files    string
	// Where the catalogs are, as a person reads it
	where lang.Text
}

// A layer read from a folder and when it was read
type readLayer struct {
	layer
	at time.Time
}

// A language made for a profile, and the fingerprint of the layers it was made from
type made struct {
	language *lang.Language
	of       string
}

// Something wrong in a catalog, which the Doctor says: where it is and what
type Problem struct {
	// Where the catalog is, a file or a pack's source
	Where lang.Text
	// Language it is of
	Language string
	Text     lang.Text
}

// How long what a profile's own catalog folder holds is taken as read
const fresh = 3 * time.Second

func New(cfg *config.Config) *Languages {
	l := &Languages{config: cfg, made: map[string]*made{}, read: map[string]*readLayer{}}
	languagesconfig.Register(cfg, l.options)
	cfg.Guard(languagesconfig.Use, config.Guard{Check: func(values *config.Config, _ string, value any) error {
		id, _ := value.(string)
		if id = strings.TrimSpace(id); id == "" {
			return nil
		}
		if _, ok := l.Resolve(values, id); !ok {
			return lang.Errorf("%s is no language icebath has. Pick one of %s.", id, lang.List(l.Ids(values)...))
		}
		return nil
	}})
	return l
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (l *Languages) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = l
	}
	l.Registry.Register(registrant)
}

// Catalogs of a file tree: a folder of YAML files for each language, or one YAML file named for the language; what does not read is a
// problem of the layer and is left out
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

// Adds the words of one file to the language, a file that does not parse and words whose placeholders differ from their English
// noted as problems and left out
func (l *layer) add(tree fs.FS, file, id string, where lang.Text) {
	shown := lang.T("%s, in %s", file, where)
	data, err := fs.ReadFile(tree, file)
	if err != nil {
		l.problems = append(l.problems, Problem{Where: shown, Language: id, Text: lang.T("The file could not be read: %s", err)})
		return
	}
	catalog, err := lang.Parse(data)
	if err != nil {
		l.problems = append(l.problems, Problem{Where: shown, Language: id, Text: lang.T("The file does not read as a catalog: %s", err)})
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

// Whether the words under the key take the arguments of its English, and what is wrong when they do not. Words under a structural name
// are taken as they are: their English is the registry's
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
		return lang.T("%q is no text whose words follow a count, and its entry gives forms of a plural.", key), false
	}
	for form, words := range entry.Forms {
		if !lang.Agree(english, words, form, true) {
			return lang.T("The %s form of %q takes other placeholders than its English.", lang.FormName(form), key), false
		}
	}
	return lang.Text{}, true
}

// The English format a key stands for, the other form of a plural, and whether it is a plural, as lang.Parts reads a key: its English,
// the one and the other form of a plural apart by lang.PluralMark, or the English and its context in the marks of a context. A structural
// name stands for no English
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

// Plural entries of a catalog of the language whose forms are not those its CLDR rules use for whole numbers and no other, the rule the
// bundled catalogs are held to: the forms each has, by key; none when every one keeps it. lang.Needed says the forms the language needs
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

// Whether the language, or one it falls back to, is one icebath carries, English among them: one icebath speaks by its own words
func Speaks(id string) bool {
	return slices.ContainsFunc(lang.Fallbacks(lang.Normalize(id)), Carries)
}

// Whether words a pack brings for the text of the key in the language would take the place of icebath's own: the language is one icebath
// speaks and the text one it carries words for. A pack leaves those out, so none changes what icebath itself says, its approval prompts
// among it, in a language icebath speaks, nor in one that falls back to such a language and that a computer could pick on its own
func Replaces(id, key string) bool {
	return Speaks(id) && carriedKeys()[key]
}

// Keys of every bundled catalog: the texts icebath carries words for; read once
var carriedKeys = sync.OnceValue(func() map[string]bool {
	keys := map[string]bool{}
	for _, catalog := range bundled().catalogs {
		for key := range catalog {
			keys[key] = true
		}
	}
	return keys
})

// Catalogs a profile keeps of its own, and those of the catalog folder its settings name in place of the bundled ones, read again once
// their files changed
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

// Names and versions of the YAML files of a folder of catalogs, one level of folders deep (fsx.Settled); empty for a folder that is not
// there. While a file changed a moment ago, as a change right after it may keep its version, the fingerprint ends in the time of the look,
// so no two looks then are taken for the same files and what was read is read again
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

// Words of a folder of catalogs laid out as a profile's own, such as a language pack's: by language, what was wrong in them and left out,
// and a fingerprint of the names and versions of its files, which changes once they do
type Words struct {
	Catalogs map[string]lang.Catalog
	Problems []Problem
	Files    string
}

// Words of a folder of catalogs as its files are now, where saying where they are as a person reads it
func ReadWords(dir string, where lang.Text) Words {
	read := Words{Catalogs: map[string]lang.Catalog{}, Files: listing(dir)}
	if read.Files != "" {
		got := readFolder(os.DirFS(dir), where)
		read.Catalogs, read.Problems = got.catalogs, got.problems
	}
	return read
}

// Words of a folder of catalogs as the host keeps them, read again once its files changed and at most every few seconds; the catalogs
// are the host's, which a caller copies before it changes them
func (l *Languages) Kept(dir string, where lang.Text) Words {
	got := l.folder(dir, where)
	return Words{Catalogs: got.catalogs, Problems: got.problems, Files: got.files}
}

// The profile's own catalogs
func (l *Languages) own(cfg *config.Config) layer {
	return l.folder(filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder), lang.T("the profile's own catalogs"))
}

// Catalogs in place of the bundled ones: those of the catalog folder the settings name when it is a folder, else the bundled ones
func (l *Languages) base(cfg *config.Config) layer {
	if dir := strings.TrimSpace(cfg.GetString(languagesconfig.Folder)); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return l.folder(dir, lang.T("the catalog folder %s", dir))
		}
	}
	return bundled()
}

// Ids of the languages of the profile of the settings: English, the bundled ones, those its own catalogs and its packs bring, sorted
// with English first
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

// The language of the profile a value stands for: an id, a name, a tag or a locale, false for none it has
func (l *Languages) Resolve(cfg *config.Config, value string) (string, bool) {
	ids := l.Ids(cfg)
	return lang.Resolve(value, func(id string) bool { return slices.Contains(ids, id) })
}

// The language of the id as the profile speaks it: the words of its packs, its own catalogs and the bundled ones, of the id and of each
// tag it falls back to, then the English of the sites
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

// The layers a language of a profile speaks with, first wins, where their words come from as a person reads each, what the language is,
// and a fingerprint of what they were read from
type stack struct {
	known   lang.Known
	layers  []lang.Catalog
	sources []lang.Text
	stamp   string
}

// The layers of the language of the id for the profile: its packs, the profile's own catalogs and the bundled ones (or those of the
// catalog folder), of the id and of each tag it falls back to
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

// Every entry of the language of the profile from all its layers, the first layer's words winning, which a window speaks it with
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

// Where the words of the language of the profile come from, as a person reads each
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

// The language the profile of the settings speaks to a person: the one it chose, else the first of those told of the person that it has
// (what a chat app says of them, what a program accepts), else this computer's, else English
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

// The language a request of a window speaks: the one the window names, which it resolved itself, else what the profile the window works
// on speaks; the profile in use when the window names none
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

// The language a request of the HTTP API speaks, by the languages the program accepts in the order it prefers them, after the profile's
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

// Languages the setting may name, each by what it calls itself and what English calls it
func (l *Languages) options(values *config.Config) []config.Option {
	var options []config.Option
	for _, id := range l.Ids(values) {
		known, _ := lang.Describe(id)
		options = append(options, config.Option{Value: id, Title: known.Endonym, About: known.English})
	}
	return options
}

// Folders of the profile's catalogs a person writes: its own, and the catalog folder its settings name
func (l *Languages) Folders(cfg *config.Config) []string {
	folders := []string{filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder)}
	if dir := strings.TrimSpace(cfg.GetString(languagesconfig.Folder)); dir != "" {
		folders = append(folders, dir)
	}
	return folders
}

// What is wrong in the catalogs of the profile: its own, those of the catalog folder, the packs, and the bundled ones: what does not
// read, words whose placeholders differ from their English, and texts that name nothing icebath says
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
				Text: lang.T("%q is no language id, so the pack is left out.", pack.Language)})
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

// The problem of the texts of a catalog that name nothing icebath says, none when every one names something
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
	return []Problem{{Where: where, Language: id, Text: lang.N(len(named), "%[1]d text names nothing icebath says: %[2]q.",
		"%[1]d texts name nothing icebath says, such as %[2]q.", len(named), named[0])}}
}

// Every text icebath says that the profile knows of: the keys of every bundled language, and the copy of the settings of the profile by
// its English
func (l *Languages) Reference(cfg *config.Config) map[string]bool {
	texts := map[string]bool{}
	for _, catalog := range bundled().catalogs {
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

// Copy of a setting and of the fields of its entries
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

// How many of the texts of the reference the language of the profile says in its own words; English says every one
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

// Writes the texts the language of the profile lacks into the profile's own folder of catalogs, each with no words, for a translator to
// fill in; the file and how many texts it holds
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
		return "", 0, lang.Errorf("The folder of the profile's own catalogs could not be made: %w", err)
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

// What the language of the id is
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
