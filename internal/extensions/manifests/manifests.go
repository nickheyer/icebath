package manifests

import (
	"bytes"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Level indicates the severity of a manifest validation finding.
type Level int

const (
	// Noted is informational and does not affect installation.
	Noted Level = iota + 1
	// Warned indicates ignored fields, fallbacks, or likely mistakes that still allow installation.
	Warned
	// Refused blocks loading or installation.
	Refused
)

// StylesKey is the manifest key and the folder name under which an extension can name style files, which icebath reads nothing from.
const StylesKey = "styles"

// NoStyles is the warning for an extension that names style files or holds a styles folder of them: every icebath client keeps its own
// look, so an extension carries none.
const NoStyles = "Extensions carry no styles: each icebath client keeps its own look, so icebath ignores the style files of this extension."

// Finding describes one manifest validation issue and its source file and line (0 if unavailable).
type Finding struct {
	File  string
	Line  int
	Level Level
	Text  string
}

// Shape describes the expected YAML node structure derived from the host struct: scalar text, list items,
// fixed mapping keys, or uniform value mappings. A nil Shape accepts any node.
type Shape struct {
	Text   bool
	Items  *Shape
	Keys   map[string]*Shape
	Values *Shape
}

// ShapeOf infers a validation Shape from a Go type's YAML tags, using own for custom-decoded types.
func ShapeOf(t reflect.Type, own map[reflect.Type]*Shape) *Shape {
	if shape, ok := own[t]; ok {
		return shape
	}
	switch t.Kind() {
	case reflect.Pointer:
		return ShapeOf(t.Elem(), own)
	case reflect.Struct:
		shape := &Shape{Keys: map[string]*Shape{}}
		for i := range t.NumField() {
			field := t.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
			if !field.IsExported() || name == "-" || name == "" {
				continue
			}
			shape.Keys[name] = ShapeOf(field.Type, own)
		}
		return shape
	case reflect.Slice, reflect.Array:
		return &Shape{Items: ShapeOf(t.Elem(), own)}
	case reflect.Map:
		return &Shape{Values: ShapeOf(t.Elem(), own)}
	case reflect.Interface:
		return nil
	}
	return &Shape{Text: true}
}

// Rules supplies host constraints for manifest validation.
type Rules struct {
	// Highest manifest format version supported by this host.
	Format int
	// Validates extension names.
	Name func(name string) bool
	// Supported runtimes and job slot kinds in this build.
	Runtimes, Slots []string
	// Supported capability kinds and request types in this build.
	Kinds, Requests []string
	// Reserved per-extension config keys that settings cannot declare.
	Reserved []string
	// Allowed path root variables (in addition to / and ~) for file grants.
	Roots []string
	// Current icebath version, or empty if unversioned.
	Version string
}

// Supported setting types mapped to canonical kind names.
var settingTypes = sync.OnceValue(func() map[string]string {
	return map[string]string{"toggle": "toggle", "bool": "toggle", "boolean": "toggle", "number": "number", "int": "number",
		"integer": "number", "decimal": "decimal", "float": "decimal", "list": "list", "duration": "duration", "secret": "text",
		"password": "text", "text": "text", "": "text"}
})

var (
	commandName = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)
	slotName    = lazyRegexp(`^[a-z_]+$`)
	// Slot placeholder syntax used inside job schedules and prompts.
	slotUse     = lazyRegexp(`\{([a-z_]+)\}`)
	upperSnake  = lazyRegexp(`^[A-Z][A-Z0-9_]*$`)
	versionLike = lazyRegexp(`^v?[0-9]+(\.[0-9]+)*([-+][0-9A-Za-z.-]+)?$`)
	// Extracts line numbers from YAML parse errors.
	errorLine = lazyRegexp(`line ([0-9]+)`)
	// Hostname or wildcard host pattern such as api.example.com or *.example.com.
	hostPattern = lazyRegexp(`^(\*\.)?[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Optional UTF-8 BOM stripped before parsing.
var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

// Check validates an extension.yaml manifest against shape and rules, returning line-sorted findings.
func Check(file string, data []byte, shape *Shape, rules Rules) []Finding {
	c := &checker{file: file, rules: rules}
	if !utf8.Valid(data) {
		c.add(nil, Refused, "%s contains invalid UTF-8 bytes and cannot be parsed.", file)
		return c.found
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(bytes.TrimPrefix(data, byteOrderMark), &doc); err != nil {
		line := 0
		if m := errorLine().FindStringSubmatch(err.Error()); m != nil {
			line, _ = strconv.Atoi(m[1])
		}
		c.found = append(c.found, Finding{File: file, Line: line, Level: Refused, Text: "Invalid YAML: " +
			strings.TrimPrefix(strs.Sentence(strs.Line(err.Error())), "yaml: ")})
		return c.found
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		c.add(nil, Refused, "%s must be a YAML mapping to serve as a manifest.", file)
		return c.found
	}
	root := doc.Content[0]
	c.shape(root, shape, "")
	c.values(root)
	slices.SortStableFunc(c.found, func(a, b Finding) int { return a.Line - b.Line })
	return c.found
}

// checker accumulates findings while validating one manifest.
type checker struct {
	file  string
	rules Rules
	found []Finding
}

func (c *checker) add(node *yaml.Node, level Level, format string, args ...any) {
	line := 0
	if node != nil {
		line = node.Line
	}
	c.found = append(c.found, Finding{File: c.file, Line: line, Level: level, Text: fmt.Sprintf(format, args...)})
}

// target dereferences YAML alias nodes.
func target(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		return node.Alias
	}
	return node
}

// shape recursively validates node structure and field names against shape.
func (c *checker) shape(node *yaml.Node, shape *Shape, at string) {
	node = target(node)
	if shape == nil || node == nil || node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return
	}
	named := strs.Filled(at, "the manifest")
	switch node.Kind {
	case yaml.ScalarNode:
		if !shape.Text {
			c.add(node, Refused, "%s must be %s, not text.", strs.Capital(named), takes(shape))
		}
	case yaml.SequenceNode:
		if shape.Items == nil {
			c.add(node, Refused, "%s must be %s, not a list.", strs.Capital(named), takes(shape))
			return
		}
		for _, item := range node.Content {
			c.shape(item, shape.Items, at)
		}
	case yaml.MappingNode:
		if shape.Keys == nil && shape.Values == nil {
			c.add(node, Refused, "%s must be %s, not a mapping.", strs.Capital(named), takes(shape))
			return
		}
		known := slices.Sorted(maps.Keys(shape.Keys))
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			inner := key.Value
			if at != "" {
				inner = at + "." + key.Value
			}
			if shape.Keys == nil {
				c.shape(value, shape.Values, inner)
				continue
			}
			sub, ok := shape.Keys[key.Value]
			switch {
			case !ok && at == "" && key.Value == StylesKey:
				c.add(key, Warned, "%s", NoStyles)
				continue
			case !ok:
				said := fmt.Sprintf("%s has unknown key %s; ignored.", strs.Capital(named), key.Value)
				if near := Nearest(key.Value, known); near != "" {
					said += " Did you mean " + near + "?"
				}
				c.add(key, Warned, "%s", said)
				continue
			}
			c.shape(value, sub, inner)
		}
	}
}

// takes formats the allowed YAML node kinds for shape.
func takes(shape *Shape) string {
	var forms []string
	if shape.Text {
		forms = append(forms, "text")
	}
	if shape.Items != nil {
		forms = append(forms, "a list")
	}
	if shape.Keys != nil || shape.Values != nil {
		forms = append(forms, "a mapping")
	}
	return strs.Or(forms)
}

// get looks up key in a mapping node, returning nil if absent.
func get(node *yaml.Node, key string) *yaml.Node {
	node = target(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return target(node.Content[i+1])
		}
	}
	return nil
}

// text returns the trimmed string value of a scalar node, or empty if null or non-scalar.
func text(node *yaml.Node) string {
	node = target(node)
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return ""
	}
	return strings.TrimSpace(node.Value)
}

// words extracts non-empty trimmed strings and their nodes from a scalar or sequence node.
func words(node *yaml.Node) ([]string, []*yaml.Node) {
	node = target(node)
	if node == nil {
		return nil, nil
	}
	if node.Kind == yaml.ScalarNode {
		if word := text(node); word != "" {
			return []string{word}, []*yaml.Node{node}
		}
		return nil, nil
	}
	var out []string
	var nodes []*yaml.Node
	if node.Kind == yaml.SequenceNode {
		for _, item := range node.Content {
			if word := text(item); word != "" {
				out, nodes = append(out, word), append(nodes, item)
			}
		}
	}
	return out, nodes
}

// items returns the element nodes of a sequence node.
func items(node *yaml.Node) []*yaml.Node {
	node = target(node)
	if node == nil || node.Kind != yaml.SequenceNode {
		return nil
	}
	return node.Content
}

// local reports whether name resolves to a clean path inside the extension folder.
func local(name string) bool {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(name)))
	return clean != "." && filepath.IsLocal(clean)
}

// values validates field contents and cross-field rules on the manifest root node.
func (c *checker) values(root *yaml.Node) {
	r := c.rules
	if format := text(get(root, "format")); format != "" {
		if n, err := strconv.Atoi(format); err != nil || n > r.Format {
			c.add(get(root, "format"), Refused, "Manifest format %s exceeds the maximum supported format %d.", format, r.Format)
		}
	}
	name := text(get(root, "name"))
	switch {
	case name == "":
		c.add(root, Refused, "Manifest requires a name using lowercase letters, digits, hyphens, or underscores.")
	case r.Name != nil && !r.Name(name):
		c.add(get(root, "name"), Refused, "Invalid name %s: use up to 64 lowercase letters, digits, hyphens, or underscores, and avoid "+
			"reserved setting names.", name)
	}
	if text(get(root, "title")) == "" {
		c.add(root, Noted, "No title specified; the extension name will be displayed.")
	}
	switch version := text(get(root, "version")); {
	case version == "":
		c.add(root, Warned, "No version specified, so the extension's details and the update list show no version.")
	case !versionLike().MatchString(version):
		c.add(get(root, "version"), Warned, "Version %s is not comparable; use a semver form such as 1.2.0.", strs.Typed(version))
	}
	if text(get(root, "description")) == "" {
		c.add(root, Warned, "No description specified; catalog and review views will leave it blank.")
	}
	if needs := text(get(root, "icebath")); needs != "" {
		bare := strings.TrimSpace(strings.TrimPrefix(needs, ">="))
		switch {
		case strings.ContainsAny(bare, ",<>=!~^ "):
			c.add(get(root, "icebath"), Warned, "icebath constraint expects a single version or >= version, not %s.", strs.Typed(needs))
		case !versionLike().MatchString(bare):
			c.add(get(root, "icebath"), Warned, "Invalid icebath version %s.", strs.Typed(needs))
		case r.Version != "" && r.Version != "dev" && strs.CompareVersions(bare, r.Version) > 0:
			c.add(get(root, "icebath"), Refused, "Requires icebath %s, which is newer than the current version %s.", bare, r.Version)
		}
	}
	c.code(root)
	c.folders(root)
	c.commands(root)
	c.jobs(root)
	c.settings(root, name)
	c.grants(root)
	c.variables(root)
	c.servers(root)
	works, nodes := words(get(root, "works"))
	for i, other := range works {
		if r.Name != nil && !r.Name(other) {
			c.add(nodes[i], Warned, "works lists invalid extension name %s.", strs.Typed(other))
		}
	}
}

// code validates runtime, entry point, declared capabilities, and resource limits.
func (c *checker) code(root *yaml.Node) {
	runtime := strings.ToLower(text(get(root, "runtime")))
	entry, nodes := words(get(root, "entry"))
	switch {
	case runtime == "" && len(entry) == 1 && strings.HasSuffix(strings.ToLower(entry[0]), ".wasm"):
		runtime = "wasm"
		c.add(nodes[0], Noted, "No runtime specified; entry %s will run as a WebAssembly module.", entry[0])
	case runtime == "" && len(entry) > 0:
		runtime = "program"
		c.add(nodes[0], Noted, "No runtime specified; entry %s will run as a native program.", entry[0])
	}
	switch {
	case runtime != "" && runtime != "program" && runtime != "wasm":
		c.add(get(root, "runtime"), Refused, "Unsupported runtime %s; must be program or wasm.", runtime)
	case runtime != "" && !slices.Contains(c.rules.Runtimes, runtime):
		c.add(get(root, "runtime"), Refused, "Runtime %s is not supported by this icebath build.", runtime)
	}
	switch {
	case runtime != "" && len(entry) == 0:
		c.add(root, Refused, "Runtime %s requires an entry command or file.", runtime)
	case runtime == "wasm" && len(entry) != 1:
		c.add(get(root, "entry"), Refused, "Runtime wasm accepts only a single entry pointing to the module file.")
	case len(entry) > 0 && !local(entry[0]):
		c.add(nodes[0], Refused, "Entry %s must be a relative path inside the extension folder.", entry[0])
	}
	adds := get(root, "adds")
	tools, _ := words(get(adds, "tools"))
	hooks, _ := words(get(adds, "hooks"))
	if runtime == "" && len(tools)+len(hooks) > 0 {
		c.add(adds, Refused, "Declares tools or hooks in adds, but no runtime or entry is configured to execute them.")
	}
	limits := get(root, "limits")
	if memory := text(get(limits, "memory_mb")); memory != "" {
		if n, err := strconv.Atoi(memory); err != nil || n < 16 || n > 4096 {
			c.add(get(limits, "memory_mb"), Refused, "limits.memory_mb is %s; must be between 16 and 4096.", memory)
		}
	}
	if seconds := text(get(limits, "call_seconds")); seconds != "" {
		if n, err := strconv.Atoi(seconds); err != nil || n < 0 {
			c.add(get(limits, "call_seconds"), Refused, "limits.call_seconds is %s; must be a non-negative integer (0 for default).",
				seconds)
		}
	}
}

// folders verifies that skills and locales paths stay within the extension folder.
func (c *checker) folders(root *yaml.Node) {
	for _, key := range []string{"skills", "locales"} {
		names, nodes := words(get(root, key))
		for i, name := range names {
			if !local(name) {
				c.add(nodes[i], Refused, "%s path %s must stay within the extension folder.", strs.Capital(key), name)
			}
		}
	}
}

// commands validates slash command names, prompts, and descriptions.
func (c *checker) commands(root *yaml.Node) {
	seen := map[string]bool{}
	commandPattern := commandName()
	for _, item := range items(get(root, "commands")) {
		name := strings.TrimPrefix(text(get(item, "name")), "/")
		switch {
		case !commandPattern.MatchString(name):
			c.add(item, Refused, "Invalid command name %s; use lowercase letters, digits, hyphens, or underscores.", strs.Typed(name))
		case text(get(item, "prompt")) == "":
			c.add(item, Refused, "Command %s has no prompt.", name)
		case seen[name]:
			c.add(item, Warned, "Command %s is declared more than once; the first definition will be used.", name)
		}
		if text(get(item, "about")) == "" && name != "" {
			c.add(item, Noted, "Command %s has no about description; /help will show a generic summary.", name)
		}
		seen[name] = true
	}
}

// jobs validates scheduled jobs, their parameter slots, and slot usage in schedules and prompts.
func (c *checker) jobs(root *yaml.Node) {
	seen := map[string]bool{}
	commandPattern := commandName()
	slotPattern := slotName()
	usePattern := slotUse()
	for _, item := range items(get(root, "jobs")) {
		name := text(get(item, "name"))
		skills, _ := words(get(item, "skills"))
		switch {
		case !commandPattern.MatchString(name):
			c.add(item, Refused, "Invalid job name %s; use lowercase letters, digits, hyphens, or underscores.", strs.Typed(name))
		case text(get(item, "schedule")) == "":
			c.add(item, Refused, "Job %s has no schedule.", name)
		case text(get(item, "prompt")) == "" && len(skills) == 0:
			c.add(item, Refused, "Job %s must define a prompt or at least one skill.", name)
		case seen[name]:
			c.add(item, Warned, "Job %s is declared more than once.", name)
		}
		seen[name] = true
		declared := map[string]bool{}
		for _, node := range items(get(item, "slots")) {
			named := text(get(node, "name"))
			kind := strs.Filled(text(get(node, "kind")), "text")
			switch {
			case !slotPattern.MatchString(named):
				c.add(node, Refused, "Job %s has invalid slot name %s; use lowercase letters and underscores.", name,
					strs.Typed(named))
			case !slices.Contains(c.rules.Slots, kind):
				c.add(get(node, "kind"), Refused, "Slot %s in job %s has invalid kind %s; valid kinds are %s.", named, name, kind,
					strs.Or(c.rules.Slots))
			}
			declared[named] = true
		}
		used := map[string]bool{}
		for _, m := range usePattern.FindAllStringSubmatch(text(get(item, "schedule"))+" "+text(get(item, "prompt")), -1) {
			used[m[1]] = true
		}
		for _, slot := range slices.Sorted(maps.Keys(used)) {
			if !declared[slot] {
				c.add(item, Warned, "Job %s references {%s} in its schedule or prompt, which is not defined in slots.", name, slot)
			}
		}
		for _, slot := range slices.Sorted(maps.Keys(declared)) {
			if slot != "" && !used[slot] {
				c.add(item, Noted, "Slot %s in job %s is unused by its schedule or prompt.", slot, name)
			}
		}
	}
}

// settings validates setting keys, types, defaults, options, UI copy, and env var bindings.
func (c *checker) settings(root *yaml.Node, extension string) {
	seen := map[string]bool{}
	section := strs.Filled(text(get(root, "title")), extension)
	kinds := settingTypes()
	for _, item := range items(get(root, "settings")) {
		key := text(get(item, "key"))
		switch {
		case !config.Named(key) || slices.Contains(c.rules.Reserved, key):
			c.add(item, Refused, "Invalid setting key %s; use lowercase letters, digits, hyphens, or underscores, and avoid %s.",
				strs.Typed(key), strs.Or(c.rules.Reserved))
			continue
		case seen[key]:
			c.add(item, Warned, "Setting %s is declared more than once; the last definition will be used.", key)
		}
		seen[key] = true
		kind, known := kinds[strings.ToLower(text(get(item, "type")))]
		if !known {
			c.add(get(item, "type"), Warned, "Setting %s has unknown type %s; falling back to text. Valid types: "+
				"toggle, number, decimal, list, duration, secret, or text.", key, text(get(item, "type")))
			kind = "text"
		}
		if node := get(item, "default"); node != nil && node.Tag != "!!null" {
			if why := defaulted(kind, node); why != "" {
				c.add(node, Warned, "Default for setting %s %s; leaving default empty.", key, why)
			}
		}
		if options := items(get(item, "options")); len(options) > 0 && kind != "text" {
			c.add(get(item, "options"), Warned, "Setting %s defines options, which only apply to text settings.", key)
		}
		switch split := strings.ToLower(strings.TrimSpace(text(get(item, "split")))); {
		case split == "":
		case kind != "list":
			c.add(get(item, "split"), Warned, "Setting %s specifies split, which only applies to list settings.", key)
		case !slices.Contains(config.SplitNames, split):
			c.add(get(item, "split"), Warned, "Setting %s uses unknown split mode %s; falling back to words. Valid modes: %s.",
				key, split, strs.Or(config.SplitNames))
		}
		title := text(get(item, "title"))
		if title == "" {
			c.add(item, Noted, "Setting %s has no title; its key will be shown instead.", key)
			title = key
		}
		for _, problem := range Copy(title, strs.Sentence(text(get(item, "about"))), text(get(item, "help")), section) {
			c.add(item, Warned, "Text for setting %s: %s", key, problem)
		}
		for _, option := range items(get(item, "options")) {
			if option.Kind != yaml.MappingNode {
				continue
			}
			for _, problem := range OptionCopy(strs.Filled(text(get(option, "title")), text(get(option, "value"))), text(get(option, "about"))) {
				c.add(option, Warned, "Option text for setting %s: %s", key, problem)
			}
		}
		names, nodes := words(get(item, "env"))
		for i, name := range names {
			if !config.EnvName(name) {
				c.add(nodes[i], Refused, "Setting %s specifies invalid env var name %s.", key, strs.Typed(name))
			}
		}
	}
}

// defaulted validates that node matches the expected YAML type for kind.
func defaulted(kind string, node *yaml.Node) string {
	var err error
	switch kind {
	case "toggle":
		var on bool
		err = node.Decode(&on)
	case "number":
		var n int
		err = node.Decode(&n)
	case "decimal":
		var n float64
		err = node.Decode(&n)
	case "list":
		if node.Kind != yaml.SequenceNode && node.Kind != yaml.ScalarNode {
			return "is not a list"
		}
		return ""
	case "duration":
		var seconds int
		if err = node.Decode(&seconds); err != nil {
			return "is not a whole number of seconds"
		}
		return ""
	default:
		if node.Kind != yaml.ScalarNode {
			return "is not text"
		}
		return ""
	}
	if err != nil {
		return "is not " + map[string]string{"toggle": "true or false", "number": "a whole number", "decimal": "a number"}[kind]
	}
	return ""
}

// grants validates capability kinds, host requests, filesystem path roots, and network hosts.
func (c *checker) grants(root *yaml.Node) {
	grants := get(root, "grants")
	if grants == nil {
		return
	}
	for _, field := range []struct {
		key, what string
		known     []string
	}{{"kinds", "kind", c.rules.Kinds}, {"requests", "request", c.rules.Requests}} {
		named, nodes := words(get(grants, field.key))
		for i, word := range named {
			switch {
			case !config.Named(word):
				c.add(nodes[i], Refused, "Invalid granted %s name %s; use lowercase letters, digits, hyphens, or underscores.",
					field.what, strs.Typed(word))
			case !slices.Contains(field.known, word):
				said := fmt.Sprintf("Unknown granted %s %s; ignored.", field.what, word)
				if near := Nearest(word, field.known); near != "" {
					said += " Did you mean " + near + "?"
				}
				c.add(nodes[i], Warned, "%s", said)
			}
		}
	}
	roots := append([]string{"/", "~"}, c.rules.Roots...)
	for _, key := range []string{"read", "write"} {
		paths, nodes := words(get(grants, key))
		for i, p := range paths {
			switch {
			case !slices.ContainsFunc(roots, func(root string) bool { return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/") }):
				c.add(nodes[i], Warned, "%s grant %s is not an absolute path and will be denied. Start paths with /, ~, or %s.",
					strs.Capital(key), p, strs.And(c.rules.Roots))
			case p == "/" || p == "~" || p == "~/":
				c.add(nodes[i], Warned, "%s grant %s allows access to all files there; grant specific subfolders instead.",
					strs.Capital(key), p)
			}
		}
	}
	hosts, nodes := words(get(grants, "net"))
	hostShape := hostPattern()
	for i, host := range hosts {
		switch {
		case host == "*":
			c.add(nodes[i], Warned, "Wildcard host grant (*) allows all web hosts; list specific hosts such as api.example.com instead.")
		case !hostShape.MatchString(host):
			c.add(nodes[i], Warned, "Invalid host pattern %s; ignored. Use a hostname like api.example.com or *.example.com without scheme or path.",
				strs.Typed(host))
		}
	}
}

// variables validates environment variable names declared in needs, optional, and grants.env.
func (c *checker) variables(root *yaml.Node) {
	check := func(name string, node *yaml.Node) {
		switch {
		case !config.EnvName(name):
			c.add(node, Refused, "Invalid env var name %s; use letters, digits, and underscores without a leading digit.",
				strs.Typed(name))
		case !upperSnake().MatchString(name):
			c.add(node, Warned, "Env var %s should be uppercase with underscores (for example, MY_API_KEY).", name)
		}
	}
	for _, key := range []string{"needs", "optional"} {
		for _, item := range items(get(root, key)) {
			name := text(item)
			if item.Kind == yaml.MappingNode {
				name = text(get(item, "name"))
			}
			check(name, item)
		}
	}
	names, nodes := words(get(get(root, "grants"), "env"))
	for i, name := range names {
		check(name, nodes[i])
	}
}

// servers validates MCP server command and URL definitions.
func (c *checker) servers(root *yaml.Node) {
	servers := get(root, "servers")
	if servers == nil || servers.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(servers.Content); i += 2 {
		name, server := servers.Content[i].Value, target(servers.Content[i+1])
		command, address := text(get(server, "command")), text(get(server, "url"))
		switch {
		case command == "" && address == "":
			c.add(servers.Content[i], Warned, "MCP server %s has neither a command nor a url and cannot start.", name)
		case address != "" && !strings.HasPrefix(address, "https://") && !strings.HasPrefix(address, "http://"):
			c.add(get(server, "url"), Warned, "MCP server %s url %s must use http or https.", name, address)
		case address != "" && strings.HasPrefix(address, "http://"):
			c.add(get(server, "url"), Noted, "MCP server %s uses plain http, which is unencrypted in transit.", name)
		}
	}
}

// Copy validates setting title, about, and help text against icebath style rules, returning one issue per problem.
func Copy(title, about, help, section string) []string {
	var out []string
	switch {
	case len(title) > 28:
		out = append(out, fmt.Sprintf("title is %d characters long (max 28).", len(title)))
	case len(strings.Fields(title)) > 4:
		out = append(out, "title exceeds four words.")
	}
	if section != "" && strings.HasPrefix(strings.ToLower(title), strings.ToLower(section)+" ") {
		out = append(out, "title repeats the extension title.")
	}
	out = append(out, banned("title", title)...)
	switch {
	case about == "":
		out = append(out, "about text is missing.")
	case len(about) > 90:
		out = append(out, fmt.Sprintf("about is %d characters long (max 90).", len(about)))
	}
	out = append(out, banned("about", about)...)
	switch {
	case len(help) > 200:
		out = append(out, fmt.Sprintf("help is %d characters long (max 200).", len(help)))
	case help != "" && !strings.HasSuffix(help, ".") && !strings.HasSuffix(help, "?"):
		out = append(out, "help must end with a period or question mark.")
	}
	return out
}

// OptionCopy validates a setting option's title and about text against icebath style rules.
func OptionCopy(title, about string) []string {
	var out []string
	if len(title) > 24 {
		out = append(out, fmt.Sprintf("option title %s is %d characters long (max 24).", strs.Typed(title), len(title)))
	}
	if len(about) > 70 {
		out = append(out, fmt.Sprintf("about for %s is %d characters long (max 70).", title, len(about)))
	}
	if strings.HasSuffix(about, ".") {
		out = append(out, "about for "+title+" must not end with a period.")
	}
	return append(out, banned("about for "+title, about)...)
}

// bannedWord is a disallowed word or pattern in the titles and descriptions of settings and the name a finding gives it.
type bannedWord struct {
	pattern *regexp.Regexp
	said    string
}

// Disallowed words and patterns in the titles and descriptions of settings.
var bannedWords = sync.OnceValue(func() []bannedWord {
	return []bannedWord{
		{regexp.MustCompile(`;`), "a semicolon"}, {regexp.MustCompile(`\bits\b`), "the word its"},
		{regexp.MustCompile(`\bbackend`), "the word backend"}, {regexp.MustCompile(`\bsurface`), "the word surface"},
		{regexp.MustCompile(`one-shot|oneshot`), "the word one-shot"}, {regexp.MustCompile(`\bIcebath\b`), "capitalized Icebath (use icebath)"},
		{regexp.MustCompile(`\bpicture`), "the word picture"}, {regexp.MustCompile(`\bdirector(y|ies)\b`), "the word directory (use folder)"},
		{regexp.MustCompile(`\blog ?in\b|\blogins?\b`), "the word login (use sign in)"}, {regexp.MustCompile(`summaris`), "summarise"},
		{regexp.MustCompile(`\bturns?\b`), "the word turn"}, {regexp.MustCompile(`\bconversation`), "the word conversation"},
		{regexp.MustCompile(`\bempty\b`), "the word empty"}, {regexp.MustCompile(`\b0 for\b|zero or less`), `"0 for" or "zero or less"`},
		{regexp.MustCompile(`\bunset\b`), "the word unset"}, {regexp.MustCompile(`\bplatform`), "the word platform"},
		{regexp.MustCompile(`\bendpoint`), "the word endpoint"}, {regexp.MustCompile(`\bLLM\b`), "LLM"},
		{regexp.MustCompile(`\(.*\)`), "parentheses"}, {regexp.MustCompile(`\bassistant\b`), "the word assistant"},
		{regexp.MustCompile(`\bTUI\b`), "TUI"}, {regexp.MustCompile(`\bgateway`), "the word gateway"},
		{regexp.MustCompile(`[a-z_]+_[a-z_]+`), "a snake_case identifier"},
	}
})

// banned returns style violations for disallowed terms found in text.
func banned(what, text string) []string {
	var out []string
	for _, word := range bannedWords() {
		if word.pattern.MatchString(text) {
			out = append(out, what+" contains "+word.said+".")
		}
	}
	return out
}

// Nearest finds the closest match in known (edit distance <= 2 or shared prefix), or empty if none.
func Nearest(word string, known []string) string {
	best, at := "", 3
	for _, candidate := range known {
		if d := distance(strings.ToLower(word), strings.ToLower(candidate)); d < at {
			best, at = candidate, d
		}
	}
	if best == "" && len(word) >= 3 {
		for _, candidate := range known {
			if strings.HasPrefix(candidate, word) || strings.HasPrefix(word, candidate) && len(candidate) >= 3 {
				return candidate
			}
		}
	}
	return best
}

// distance computes the Levenshtein edit distance between a and b.
func distance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	row := make([]int, len(rb)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		prev := row[0]
		row[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			prev, row[j] = row[j], min(row[j]+1, row[j-1]+1, prev+cost)
		}
	}
	return row[len(rb)]
}
