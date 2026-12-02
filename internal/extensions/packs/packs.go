package packs

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest pack read, from a file or an address, and the longest the fetch of one from an address may take
const (
	MaxBytes   = 1 << 20
	FetchLimit = 15 * time.Second
)

// Name an export gives a pack when the person gives none
const DefaultName = "my-icebath-pack"

// Mark some editors put at the start of a file of UTF-8, which a pack is read without
var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

var (
	// Full commit an extension of a pack is pinned to
	commit = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	// Key of a seed that says it holds a secret, as alpha's packs tell one
	secretKey = regexp.MustCompile(`(?i)(token|secret|passw(or)?d|api[_-]?key|private[_-]?key|credential|auth)`)
	// Owner and repository of a GitHub shorthand, such as nickheyer/clock-widget
	shorthand = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	// GitHub repository of an https address, its .git left out, which an export writes as the shorthand
	github = regexp.MustCompile(`^https://github\.com/([^/\s]+)/([^/\s#]+?)(?:\.git)?/?$`)
)

// Keys of a pack at its top, those of its metadata whether at the top or under pack, and those of each of its extensions
var (
	topKeys   = []string{"name", "description", "author", "version", "pack", "plugins", "config", "skills"}
	metaKeys  = []string{"name", "description", "author", "version"}
	entryKeys = []string{"name", "repo", "source", "ref", "version", "subdir"}
)

// Keys a pack never sets for an extension, at any depth: what grants it trust, as alpha's packs keep them
var reservedKeys = []string{"granted_capabilities", "capabilities_consent"}

// Words of the section of an extension the host keeps for itself, which a pack never sets: whether it loads, what its services use and what
// the person allows it
var ownWords = extensionsconfig.Reserved

// A pack: a named set of extensions, each pinned to a commit, the settings it seeds for them and the skills it brings, as a person installs
// them in one go
type Pack struct {
	Name, Description, Author, Version string
	// Under plugins, in the order the pack lists them
	Extensions []Entry
	// Under config, in the order the pack gives them
	Seeds  []Seed
	Skills []string
}

// One extension of a pack: by its name in the catalog, or by its repository with a folder of it, at the full commit it is pinned to. A
// repository given with a name installs the repository, the name what the pack calls it
type Entry struct {
	Name, Repo, Subdir string
	// Full commit, lower case
	Ref string
}

// What a person calls the entry: its name, else its repository with its folder
func (e Entry) Shown() string {
	switch {
	case e.Name != "":
		return e.Name
	case e.Subdir != "":
		return e.Repo + "#" + e.Subdir
	}
	return e.Repo
}

// Address the repository of the entry is fetched from: the GitHub repository of a shorthand, else the address as given; empty for an entry
// of the catalog
func (e Entry) Address() string {
	if shorthand.MatchString(e.Repo) {
		return "https://github.com/" + e.Repo
	}
	return e.Repo
}

// Settings a pack seeds for one extension: their keys under its section, in the order the pack gives them, and their values
type Seed struct {
	Extension string
	Keys      []string
	Values    map[string]any
}

// Settings the pack seeds for the extension of the name, false when it seeds none
func (p *Pack) Seed(name string) (Seed, bool) {
	for _, seed := range p.Seeds {
		if seed.Extension == name {
			return seed, true
		}
	}
	return Seed{}, false
}

// Why a key may never travel in a pack: reserved for what grants trust or for the host's own words, secret for one that says it holds a
// secret; empty when it may
func Forbidden(key string, top bool) string {
	switch {
	case slices.Contains(reservedKeys, key), strings.HasPrefix(key, "allow_"), top && slices.Contains(ownWords, key):
		return "reserved"
	case secretKey.MatchString(key):
		return "secret"
	}
	return ""
}

// Whether a value seeded holds a secret the patterns of the tree know standing on its own, such as a token with a vendor's prefix, a
// private key or a password in an address
func Secret(value any) bool {
	switch v := value.(type) {
	case string:
		return redact.Holds(v)
	case []any:
		return slices.ContainsFunc(v, Secret)
	case map[string]any:
		for _, item := range v {
			if Secret(item) {
				return true
			}
		}
	}
	return false
}

// Copy of the values with every key that may never travel in a pack and every value that holds a secret left out, at every depth, and the
// dotted keys left out
func Strip(values map[string]any) (map[string]any, []string) {
	var left []string
	return strip(values, "", true, &left).(map[string]any), left
}

func strip(value any, path string, top bool, left *[]string) any {
	switch v := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for _, key := range sortedKeys(v) {
			if Forbidden(key, top) != "" || Secret(v[key]) && !container(v[key]) {
				*left = append(*left, path+key)
				continue
			}
			out[key] = strip(v[key], path+key+".", false, left)
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if Secret(item) && !container(item) {
				*left = append(*left, strings.TrimSuffix(path, "."))
				continue
			}
			out = append(out, strip(item, path, false, left))
		}
		return out
	}
	return value
}

// Whether the value holds others, whose secrets are left out one by one
func container(value any) bool {
	switch value.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}

func sortedKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// Reads a pack from the bytes of its file, refused in words that name the line of what is wrong: larger than a pack may be, not UTF-8, not
// YAML, no mapping, a key no pack takes, no name, no extensions, an extension with neither a name nor a repository or pinned to what is no
// full commit, a seed that sets a key reserved for what grants trust or one that says it holds a secret, a value that holds a secret, a key
// that is not text. The source is how the person named the pack, which the refusals say
func Read(data []byte, source string) (*Pack, error) {
	source = strs.Filled(strings.TrimSpace(source), "pack")
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("The pack %s is larger than %s, the most a pack may be.", source, strs.Size(MaxBytes))
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("The pack %s is not text icebath can read: it holds bytes that are not UTF-8.", source)
	}
	data = bytes.TrimPrefix(data, byteOrderMark)
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("The pack %s is not YAML icebath can read: %s.", source, strings.TrimSuffix(strs.Line(err.Error()), "."))
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, fmt.Errorf("The pack %s is empty. A pack names itself and lists its extensions under plugins.", source)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, refuse(root, "The pack %s is no mapping of keys. A pack names itself and lists its extensions under plugins.", source)
	}
	r := reader{source: source}
	pack := &Pack{}
	top, err := r.mapping(root, topKeys, "at its top")
	if err != nil {
		return nil, err
	}
	meta := top
	if node, ok := top["pack"]; ok && !blank(node) {
		if meta, err = r.mapping(node, metaKeys, "under pack"); err != nil {
			return nil, err
		}
	}
	if pack.Name, err = r.text(meta["name"], "name"); err != nil {
		return nil, err
	}
	if pack.Name == "" {
		return nil, refuse(root, "The pack %s has no name. Give it one under name.", source)
	}
	for _, field := range []struct {
		key  string
		into *string
	}{{"description", &pack.Description}, {"author", &pack.Author}, {"version", &pack.Version}} {
		if field.key == "author" {
			if *field.into, err = r.author(meta[field.key]); err != nil {
				return nil, err
			}
			continue
		}
		if *field.into, err = r.text(meta[field.key], field.key); err != nil {
			return nil, err
		}
	}
	if pack.Extensions, err = r.entries(top["plugins"], root); err != nil {
		return nil, err
	}
	if pack.Seeds, err = r.seeds(top["config"]); err != nil {
		return nil, err
	}
	if pack.Skills, err = r.skills(top["skills"]); err != nil {
		return nil, err
	}
	return pack, nil
}

// Reads the nodes of one pack, which its refusals name
type reader struct {
	source string
}

// Refusal of what the node holds, the line it is on first
func refuse(node *yaml.Node, format string, args ...any) error {
	return fmt.Errorf("Line %d: %s", node.Line, fmt.Sprintf(format, args...))
}

// Whether the node holds nothing: absent, null or no text
func blank(node *yaml.Node) bool {
	return node == nil || node.Kind == yaml.ScalarNode && (node.Tag == "!!null" || node.Tag == "!!str" && strings.TrimSpace(node.Value) == "")
}

// Values of a mapping node by key, a key no mapping of its place takes refused, as is a key given twice and one that is not text. Where
// says the place as a sentence ends with it, such as "at its top" or "under pack"
func (r reader) mapping(node *yaml.Node, keys []string, where string) (map[string]*yaml.Node, error) {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode {
		return nil, refuse(node, "The pack %s must hold a mapping of keys %s.", r.source, where)
	}
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nil, refuse(key, "The pack %s has a key %s %s that is not text.", r.source, strs.Typed(key.Value), where)
		}
		if !slices.Contains(keys, key.Value) {
			return nil, refuse(key, "The pack %s has the key %s %s, which no pack takes there. It takes %s.", r.source, key.Value, where,
				strs.And(keys))
		}
		if _, twice := out[key.Value]; twice {
			return nil, refuse(key, "The pack %s gives %s twice %s.", r.source, key.Value, where)
		}
		out[key.Value] = value
	}
	return out, nil
}

// Text of a scalar node, trimmed; empty for none
func (r reader) text(node *yaml.Node, key string) (string, error) {
	if blank(node) {
		return "", nil
	}
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.ScalarNode {
		return "", refuse(node, "%s of the pack %s must be text.", strs.Capital(key), r.source)
	}
	return strings.TrimSpace(node.Value), nil
}

// Who made the pack: a name, or a name with an email and an address
func (r reader) author(node *yaml.Node) (string, error) {
	if blank(node) || node.Kind == yaml.ScalarNode {
		return r.text(node, "author")
	}
	fields, err := r.mapping(node, []string{"name", "email", "url"}, "under author")
	if err != nil {
		return "", err
	}
	var parts []string
	for _, key := range []string{"name", "email", "url"} {
		text, err := r.text(fields[key], "author's "+key)
		if err != nil {
			return "", err
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, ", "), nil
}

// Extensions the pack lists under plugins, at least one, each pinned
func (r reader) entries(node, root *yaml.Node) ([]Entry, error) {
	if blank(node) {
		return nil, refuse(root, "The pack %s lists no extension. List them under plugins, each with its name in the catalog or its "+
			"repository, and the commit it is pinned to under ref.", r.source)
	}
	if node.Kind != yaml.SequenceNode {
		return nil, refuse(node, "Plugins of the pack %s must be a list of extensions.", r.source)
	}
	if len(node.Content) == 0 {
		return nil, refuse(node, "The pack %s lists no extension under plugins.", r.source)
	}
	var out []Entry
	for i, item := range node.Content {
		entry, err := r.entry(item, i)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, nil
}

// What one item of plugins is called in a refusal: its name or repository, else its place in the list
func label(item *yaml.Node, index int) string {
	if item.Kind == yaml.MappingNode {
		for _, want := range []string{"name", "repo", "source"} {
			for i := 0; i+1 < len(item.Content); i += 2 {
				if item.Content[i].Value == want && item.Content[i+1].Kind == yaml.ScalarNode && strings.TrimSpace(item.Content[i+1].Value) != "" {
					return strings.TrimSpace(item.Content[i+1].Value)
				}
			}
		}
	}
	return fmt.Sprintf("number %d", index+1)
}

// One extension of plugins: a mapping with its name or its repository (source taken for repo, github: before it left out), its pin under
// ref (version taken for ref) and a folder of the repository under subdir
func (r reader) entry(item *yaml.Node, index int) (Entry, error) {
	named := label(item, index)
	if item.Kind != yaml.MappingNode {
		return Entry{}, refuse(item, "The extension %s of the pack %s must be a mapping with its name or repo and its ref.", named, r.source)
	}
	fields, err := r.mapping(item, entryKeys, "in the extension "+named)
	if err != nil {
		return Entry{}, err
	}
	if fields["repo"] != nil && fields["source"] != nil {
		return Entry{}, refuse(fields["source"], "The extension %s of the pack %s gives both repo and source, which name one thing. Keep repo.",
			named, r.source)
	}
	if fields["ref"] != nil && fields["version"] != nil {
		return Entry{}, refuse(fields["version"], "The extension %s of the pack %s gives both ref and version, which name one thing. Keep ref.",
			named, r.source)
	}
	var e Entry
	if e.Name, err = r.text(fields["name"], "name"); err != nil {
		return Entry{}, err
	}
	repo := fields["repo"]
	if repo == nil {
		repo = fields["source"]
	}
	if e.Repo, err = r.text(repo, "repo"); err != nil {
		return Entry{}, err
	}
	e.Repo = strings.TrimSpace(strings.TrimPrefix(e.Repo, "github:"))
	if e.Name == "" && e.Repo == "" {
		return Entry{}, refuse(item, "The extension %s of the pack %s has neither a name nor a repo. Give its name in the catalog, or its "+
			"repository as owner/repo or a git address.", named, r.source)
	}
	pin := fields["ref"]
	if pin == nil {
		pin = fields["version"]
	}
	if blank(pin) {
		return Entry{}, refuse(item, "The extension %s of the pack %s is pinned to nothing. Pin it under ref to the full 40-character "+
			"commit it is installed at, so the pack installs the same code every time.", named, r.source)
	}
	if e.Ref, err = r.text(pin, "ref"); err != nil {
		return Entry{}, err
	}
	if !commit.MatchString(e.Ref) {
		return Entry{}, refuse(pin, "The extension %s of the pack %s is pinned to %s, which is no commit. Branches and tags move, so a pack "+
			"pins each extension to the full 40-character commit it is installed at.", named, r.source, strs.Typed(pin.Value))
	}
	e.Ref = strings.ToLower(e.Ref)
	if node := fields["subdir"]; node != nil && node.Tag != "!!null" {
		if e.Subdir, err = r.text(node, "subdir"); err != nil {
			return Entry{}, err
		}
		if e.Subdir = strings.Trim(e.Subdir, "/"); e.Subdir == "" {
			return Entry{}, refuse(node, "The extension %s of the pack %s names no folder under subdir. Name the folder of the repository "+
				"the extension is in, or leave subdir out.", named, r.source)
		}
		if e.Repo == "" {
			return Entry{}, refuse(node, "The extension %s of the pack %s names a folder under subdir but no repository. The catalog says "+
				"the folder of an extension it lists.", named, r.source)
		}
	}
	return e, nil
}

// Settings the pack seeds, under config: a mapping of extension names to the mapping of the keys of each one's settings
func (r reader) seeds(node *yaml.Node) ([]Seed, error) {
	if blank(node) {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, refuse(node, "Config of the pack %s must be a mapping of extension names to their settings.", r.source)
	}
	var out []Seed
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || strings.TrimSpace(key.Value) == "" {
			return nil, refuse(key, "Config of the pack %s has the key %s, which is no name of an extension.", r.source, strs.Typed(key.Value))
		}
		name := strings.TrimSpace(key.Value)
		if slices.ContainsFunc(out, func(s Seed) bool { return s.Extension == name }) {
			return nil, refuse(key, "Config of the pack %s gives the settings of %s twice.", r.source, name)
		}
		seed, err := r.seed(name, value)
		if err != nil {
			return nil, err
		}
		out = append(out, seed)
	}
	return out, nil
}

// The settings seeded for one extension, every key at every depth checked
func (r reader) seed(name string, node *yaml.Node) (Seed, error) {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode {
		return Seed{}, refuse(node, "The settings the pack %s seeds for %s must be a mapping of their keys to values.", r.source, name)
	}
	if err := r.keys(name, node, "", true); err != nil {
		return Seed{}, err
	}
	seed := Seed{Extension: name, Values: map[string]any{}}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		var decoded any
		if err := value.Decode(&decoded); err != nil {
			return Seed{}, refuse(value, "The setting %s the pack %s seeds for %s does not read: %s.", key, r.source, name,
				strings.TrimSuffix(strs.Line(err.Error()), "."))
		}
		seed.Keys = append(seed.Keys, key)
		seed.Values[key] = decoded
	}
	return seed, nil
}

// Checks the keys of a mapping and of every mapping inside it, those inside lists too: each text, none reserved, none that says it holds
// a secret, and no value that holds one
func (r reader) keys(name string, node *yaml.Node, path string, top bool) error {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || strings.TrimSpace(key.Value) == "" {
				return refuse(key, "The settings the pack %s seeds for %s have a key %s that is not text.", r.source, name, strs.Typed(key.Value))
			}
			dotted := path + key.Value
			switch Forbidden(key.Value, top) {
			case "reserved":
				return refuse(key, "The pack %s sets %s of %s, which is reserved: a pack never turns an extension on, grants it anything or "+
					"says what it may reach. You agree to that as it installs.", r.source, dotted, name)
			case "secret":
				return refuse(key, "The pack %s sets %s of %s, whose name says it holds a secret. Secrets never travel in packs: the "+
					"extension asks for its keys as it installs.", r.source, dotted, name)
			}
			if err := r.keys(name, value, dotted+".", false); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if err := r.keys(name, item, path, false); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		if node.Tag == "!!str" && redact.Holds(node.Value) {
			return refuse(node, "The pack %s seeds %s of %s with what reads as a secret, such as a key or a token. Secrets never travel in "+
				"packs: the extension asks for its keys as it installs.", r.source, strings.TrimSuffix(path, "."), name)
		}
	}
	return nil
}

// Skills the pack brings, under skills: a list of the identifiers the skills hub knows them by
func (r reader) skills(node *yaml.Node) ([]string, error) {
	if blank(node) {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, refuse(node, "Skills of the pack %s must be a list of the identifiers of skills.", r.source)
	}
	var out []string
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode {
			return nil, refuse(item, "Each skill of the pack %s must be the identifier of a skill, such as official/devops/docker.", r.source)
		}
		if id := strings.TrimSpace(item.Value); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// What a person calls the repository of an address in a pack: the GitHub shorthand of a GitHub address, else the address
func Repository(address string) string {
	if m := github.FindStringSubmatch(strings.TrimSpace(address)); m != nil {
		return m[1] + "/" + m[2]
	}
	return strings.TrimSpace(address)
}

// The YAML of a pack, as an export writes it: a comment line first for each part left out and why, then the name, description, author and
// version, the extensions with their pins, the settings seeded and the skills; what is empty left out
func Write(p *Pack, left []string) ([]byte, error) {
	doc := &yaml.Node{Kind: yaml.MappingNode}
	put := func(key string, value *yaml.Node) {
		doc.Content = append(doc.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
	}
	text := func(value string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value} }
	put("name", text(strs.Filled(p.Name, DefaultName)))
	for _, field := range [][2]string{{"description", p.Description}, {"author", p.Author}, {"version", p.Version}} {
		if field[1] != "" {
			put(field[0], text(field[1]))
		}
	}
	entries := &yaml.Node{Kind: yaml.SequenceNode}
	for _, e := range p.Extensions {
		item := &yaml.Node{Kind: yaml.MappingNode}
		add := func(key, value string) {
			if value != "" {
				item.Content = append(item.Content, text(key), text(value))
			}
		}
		add("name", e.Name)
		add("repo", e.Repo)
		add("ref", e.Ref)
		add("subdir", e.Subdir)
		entries.Content = append(entries.Content, item)
	}
	put("plugins", entries)
	if len(p.Seeds) > 0 {
		seeds := &yaml.Node{Kind: yaml.MappingNode}
		for _, seed := range p.Seeds {
			values := &yaml.Node{Kind: yaml.MappingNode}
			for _, key := range seed.Keys {
				value := &yaml.Node{}
				if err := value.Encode(seed.Values[key]); err != nil {
					return nil, err
				}
				values.Content = append(values.Content, text(key), value)
			}
			seeds.Content = append(seeds.Content, text(seed.Extension), values)
		}
		put("config", seeds)
	}
	if len(p.Skills) > 0 {
		skills := &yaml.Node{Kind: yaml.SequenceNode}
		for _, id := range p.Skills {
			skills.Content = append(skills.Content, text(id))
		}
		put("skills", skills)
	}
	var b bytes.Buffer
	for _, why := range left {
		b.WriteString("# Left out: " + strs.Line(why) + "\n")
	}
	encoder := yaml.NewEncoder(&b)
	encoder.SetIndent(2)
	if err := encoder.Encode(doc); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
