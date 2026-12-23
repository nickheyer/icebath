package packs

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum pack payload size and HTTP fetch timeout.
const (
	MaxBytes   = 1 << 20
	FetchLimit = 15 * time.Second
)

// DefaultName is used when exporting a pack without an explicit name.
const DefaultName = "my-icebath-pack"

// Optional UTF-8 BOM stripped before parsing.
var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

var (
	// Full 40-character hex commit hash required for pack pins.
	commit = lazyRegexp(`^[0-9a-fA-F]{40}$`)
	// Key name heuristic matching secret/credential fields (for compatibility with pack conventions).
	secretKey = lazyRegexp(`(?i)(token|secret|passw(or)?d|api[_-]?key|private[_-]?key|credential|auth)`)
	// Owner/repo GitHub shorthand (such as lotekrelay/clock-widget).
	shorthand = lazyRegexp(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	// Matches https://github.com/owner/repo URLs to normalize them into GitHub shorthand on export.
	github = lazyRegexp(`^https://github\.com/([^/\s]+)/([^/\s#]+?)(?:\.git)?/?$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Allowed YAML keys at top level, under `pack`, and inside plugin entries.
var (
	topKeys   = []string{"name", "description", "author", "version", "pack", "plugins", "config", "skills"}
	metaKeys  = []string{"name", "description", "author", "version"}
	entryKeys = []string{"name", "repo", "source", "ref", "version", "subdir"}
)

// Legacy permission keys disallowed at any nesting level in pack config seeds.
var reservedKeys = []string{"granted_capabilities", "capabilities_consent"}

// Reserved per-extension settings keys controlled by icebath.
var ownWords = extensionsconfig.Reserved

// Pack describes a portable set of pinned extensions, config seeds, and skills for batch installation.
type Pack struct {
	Name, Description, Author, Version string
	// Extensions listed under plugins in declaration order.
	Extensions []Entry
	// Config seeds listed under config in declaration order.
	Seeds  []Seed
	Skills []string
}

// Entry represents a pinned catalog or repository extension in a pack.
type Entry struct {
	Name, Repo, Subdir string
	// Full 40-character lowercase commit hash.
	Ref string
}

// Shown returns the display identifier for the pack entry.
func (e Entry) Shown() string {
	switch {
	case e.Name != "":
		return e.Name
	case e.Subdir != "":
		return e.Repo + "#" + e.Subdir
	}
	return e.Repo
}

// Address returns the clone URL for the entry, or empty for catalog entries.
func (e Entry) Address() string {
	if shorthand().MatchString(e.Repo) {
		return "https://github.com/" + e.Repo
	}
	return e.Repo
}

// Seed holds pack config defaults for a single extension in declared key order.
type Seed struct {
	Extension string
	Keys      []string
	Values    map[string]any
}

// Seed looks up seeded settings for the named extension.
func (p *Pack) Seed(name string) (Seed, bool) {
	for _, seed := range p.Seeds {
		if seed.Extension == name {
			return seed, true
		}
	}
	return Seed{}, false
}

// Forbidden reports whether a config key is disallowed in packs ("reserved", "secret", or "").
func Forbidden(key string, top bool) string {
	switch {
	case slices.Contains(reservedKeys, key), strings.HasPrefix(key, "allow_"), top && slices.Contains(ownWords, key):
		return "reserved"
	case secretKey().MatchString(key):
		return "secret"
	}
	return ""
}

// Secret reports whether value contains any secret-like string at any nesting level.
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

// Strip removes forbidden keys and secret values from values, returning the sanitized map and dotted paths omitted.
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

// container reports whether value is a nested map or slice with individually filtered elements.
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

// Read parses and validates a pack YAML payload, returning line-prefixed errors naming source on invalid input.
func Read(data []byte, source string) (*Pack, error) {
	source = strs.Filled(strings.TrimSpace(source), "pack")
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("Pack %s exceeds the %s limit.", source, strs.Size(MaxBytes))
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("Pack %s contains invalid UTF-8 bytes.", source)
	}
	data = bytes.TrimPrefix(data, byteOrderMark)
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("Pack %s is not valid YAML: %s.", source, strings.TrimSuffix(strs.Line(err.Error()), "."))
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, fmt.Errorf("Pack %s is empty; a pack requires a name and a plugins list.", source)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, refuse(root, "Pack %s must be a YAML mapping with a name and a plugins list.", source)
	}
	r := reader{source: source}
	pack := &Pack{}
	top, err := r.mapping(root, topKeys, "at top level")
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
		return nil, refuse(root, "Pack %s requires a name.", source)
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

// reader holds context for parsing a single pack.
type reader struct {
	source string
}

// refuse formats a line-prefixed parse error (callers parse the "Line " prefix).
func refuse(node *yaml.Node, format string, args ...any) error {
	return fmt.Errorf("Line %d: %s", node.Line, fmt.Sprintf(format, args...))
}

// blank reports whether node is missing, null, or whitespace-only text.
func blank(node *yaml.Node) bool {
	return node == nil || node.Kind == yaml.ScalarNode && (node.Tag == "!!null" || node.Tag == "!!str" && strings.TrimSpace(node.Value) == "")
}

// mapping validates that node is a YAML mapping containing only allowed unique string keys.
func (r reader) mapping(node *yaml.Node, keys []string, where string) (map[string]*yaml.Node, error) {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode {
		return nil, refuse(node, "Pack %s must contain a mapping %s.", r.source, where)
	}
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nil, refuse(key, "Pack %s has non-string key %s %s.", r.source, strs.Typed(key.Value), where)
		}
		if !slices.Contains(keys, key.Value) {
			return nil, refuse(key, "Pack %s has unknown key %s %s; valid keys: %s.", r.source, key.Value, where,
				strs.And(keys))
		}
		if _, twice := out[key.Value]; twice {
			return nil, refuse(key, "Pack %s specifies duplicate key %s %s.", r.source, key.Value, where)
		}
		out[key.Value] = value
	}
	return out, nil
}

// text extracts a trimmed scalar value, or empty if blank.
func (r reader) text(node *yaml.Node, key string) (string, error) {
	if blank(node) {
		return "", nil
	}
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.ScalarNode {
		return "", refuse(node, "%s in pack %s must be a string.", strs.Capital(key), r.source)
	}
	return strings.TrimSpace(node.Value), nil
}

// author parses an author string or {name, email, url} mapping.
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

// entries parses the required plugins sequence from a pack.
func (r reader) entries(node, root *yaml.Node) ([]Entry, error) {
	if blank(node) {
		return nil, refuse(root, "Pack %s has no extensions; list them under plugins with catalog name or repo and commit ref.", r.source)
	}
	if node.Kind != yaml.SequenceNode {
		return nil, refuse(node, "plugins in pack %s must be a list of extensions.", r.source)
	}
	if len(node.Content) == 0 {
		return nil, refuse(node, "Pack %s has an empty plugins list.", r.source)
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

// label returns a readable display name for a plugin entry in error messages.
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

// entry parses one extension entry from plugins, accepting source as an alias for repo and version for ref.
func (r reader) entry(item *yaml.Node, index int) (Entry, error) {
	named := label(item, index)
	if item.Kind != yaml.MappingNode {
		return Entry{}, refuse(item, "Extension %s in pack %s must be a mapping with name or repo and ref.", named, r.source)
	}
	fields, err := r.mapping(item, entryKeys, "in extension "+named)
	if err != nil {
		return Entry{}, err
	}
	if fields["repo"] != nil && fields["source"] != nil {
		return Entry{}, refuse(fields["source"], "Extension %s in pack %s specifies both repo and source; keep only repo.",
			named, r.source)
	}
	if fields["ref"] != nil && fields["version"] != nil {
		return Entry{}, refuse(fields["version"], "Extension %s in pack %s specifies both ref and version; keep only ref.",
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
		return Entry{}, refuse(item, "Extension %s in pack %s requires either a name or a repo (catalog name, owner/repo, or git URL).", named, r.source)
	}
	pin := fields["ref"]
	if pin == nil {
		pin = fields["version"]
	}
	if blank(pin) {
		return Entry{}, refuse(item, "Extension %s in pack %s requires ref set to a full 40-character commit hash.", named, r.source)
	}
	if e.Ref, err = r.text(pin, "ref"); err != nil {
		return Entry{}, err
	}
	if !commit().MatchString(e.Ref) {
		return Entry{}, refuse(pin, "Extension %s in pack %s pins ref %s, which is not a 40-character commit hash.", named, r.source, strs.Typed(pin.Value))
	}
	e.Ref = strings.ToLower(e.Ref)
	if node := fields["subdir"]; node != nil && node.Tag != "!!null" {
		if e.Subdir, err = r.text(node, "subdir"); err != nil {
			return Entry{}, err
		}
		if e.Subdir = strings.Trim(e.Subdir, "/"); e.Subdir == "" {
			return Entry{}, refuse(node, "Extension %s in pack %s has an empty subdir; provide a subfolder or omit subdir.", named, r.source)
		}
		if e.Repo == "" {
			return Entry{}, refuse(node, "Extension %s in pack %s specifies subdir without a repository; catalog entries already record their subdirectory.", named, r.source)
		}
	}
	return e, nil
}

// seeds parses per-extension configuration defaults under config.
func (r reader) seeds(node *yaml.Node) ([]Seed, error) {
	if blank(node) {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, refuse(node, "config in pack %s must map extension names to their settings.", r.source)
	}
	var out []Seed
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || strings.TrimSpace(key.Value) == "" {
			return nil, refuse(key, "config in pack %s has invalid extension key %s.", r.source, strs.Typed(key.Value))
		}
		name := strings.TrimSpace(key.Value)
		if slices.ContainsFunc(out, func(s Seed) bool { return s.Extension == name }) {
			return nil, refuse(key, "config in pack %s defines settings for %s more than once.", r.source, name)
		}
		seed, err := r.seed(name, value)
		if err != nil {
			return nil, err
		}
		out = append(out, seed)
	}
	return out, nil
}

// seed parses and validates config defaults for one extension.
func (r reader) seed(name string, node *yaml.Node) (Seed, error) {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode {
		return Seed{}, refuse(node, "Settings for %s in pack %s must map keys to values.", name, r.source)
	}
	if err := r.keys(name, node, "", true); err != nil {
		return Seed{}, err
	}
	seed := Seed{Extension: name, Values: map[string]any{}}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		var decoded any
		if err := value.Decode(&decoded); err != nil {
			return Seed{}, refuse(value, "Setting %s for %s in pack %s is invalid: %s.", key, name, r.source,
				strings.TrimSuffix(strs.Line(err.Error()), "."))
		}
		seed.Keys = append(seed.Keys, key)
		seed.Values[key] = decoded
	}
	return seed, nil
}

// keys recursively checks config keys and values in seeds, rejecting non-string keys, reserved keys, and secrets.
func (r reader) keys(name string, node *yaml.Node, path string, top bool) error {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || strings.TrimSpace(key.Value) == "" {
				return refuse(key, "Settings for %s in pack %s contain non-string key %s.", name, r.source, strs.Typed(key.Value))
			}
			dotted := path + key.Value
			switch Forbidden(key.Value, top) {
			case "reserved":
				return refuse(key, "Pack %s cannot set reserved key %s for %s; permissions and grants are approved at install time.", r.source, dotted, name)
			case "secret":
				return refuse(key, "Pack %s cannot set secret-named key %s for %s; secrets are prompted during install.", r.source, dotted, name)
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
			return refuse(node, "Pack %s cannot set %s for %s to a secret-like value; secrets are prompted during install.", r.source, strings.TrimSuffix(path, "."), name)
		}
	}
	return nil
}

// skills parses the optional list of skill identifiers under skills.
func (r reader) skills(node *yaml.Node) ([]string, error) {
	if blank(node) {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, refuse(node, "skills in pack %s must be a list of skill IDs.", r.source)
	}
	var out []string
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode {
			return nil, refuse(item, "Each skill in pack %s must be a skill ID string such as official/devops/docker.", r.source)
		}
		if id := strings.TrimSpace(item.Value); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// Repository normalizes a GitHub HTTPS URL into owner/repo shorthand, leaving other URLs trimmed as-is.
func Repository(address string) string {
	if m := github().FindStringSubmatch(strings.TrimSpace(address)); m != nil {
		return m[1] + "/" + m[2]
	}
	return strings.TrimSpace(address)
}

// Write serializes a pack to YAML with leading comment lines noting any omitted items.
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
		b.WriteString("# Omitted: " + strs.Line(why) + "\n")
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
