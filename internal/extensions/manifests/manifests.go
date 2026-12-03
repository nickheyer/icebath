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
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How much a finding of a validation weighs
type Level int

const (
	// A fact worth knowing, which changes nothing of an install
	Noted Level = iota + 1
	// What icebath takes but works around, leaves out or does otherwise than the writer likely meant
	Warned
	// What an install refuses
	Refused
)

// One thing a validation found: the file and the line it is at, the line zero where the file has none for it
type Finding struct {
	File  string
	Line  int
	Level Level
	Text  string
}

// What a node of a manifest may hold, read off the type the host reads it into: a scalar, a list of items of a shape, a mapping of the
// keys given, or a mapping of any keys whose values are of one shape. A nil shape takes anything
type Shape struct {
	Text   bool
	Items  *Shape
	Keys   map[string]*Shape
	Values *Shape
}

// Shape of the values of a type as YAML is read into it: a struct by the yaml tags of its exported fields, a list by its items, a map by
// its values, any scalar as text; own gives the shape of a type that reads itself, such as one that takes a scalar or a mapping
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

// What a manifest is checked against that only the host knows
type Rules struct {
	// Highest format of the manifest the host reads
	Format int
	// Whether a name can be an extension's
	Name func(name string) bool
	// Forms of code this build runs, and the kinds a slot of a job may be
	Runtimes, Slots []string
	// Words grants.kinds may name that a kind of this build is granted by, and those grants.requests may name that it answers
	Kinds, Requests []string
	// Words under an extension's section the host keeps for itself, which no setting of it may take
	Reserved []string
	// Folders a path of a grant may start with by name, besides / and ~
	Roots []string
	// Version of icebath doing the check, empty for a build that says none
	Version string
}

// Types a setting of a manifest may be of, each by the kind of value it takes
var settingTypes = map[string]string{"toggle": "toggle", "bool": "toggle", "boolean": "toggle", "number": "number", "int": "number",
	"integer": "number", "decimal": "decimal", "float": "decimal", "list": "list", "duration": "duration", "secret": "text",
	"password": "text", "text": "text", "": "text"}

var (
	commandName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	slotName    = regexp.MustCompile(`^[a-z_]+$`)
	// Name in braces in a job's schedule or prompt, the slot it stands for
	slotUse     = regexp.MustCompile(`\{([a-z_]+)\}`)
	upperSnake  = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	versionLike = regexp.MustCompile(`^v?[0-9]+(\.[0-9]+)*([-+][0-9A-Za-z.-]+)?$`)
	// Line a YAML error names
	errorLine = regexp.MustCompile(`line ([0-9]+)`)
	// A host or a pattern of hosts, such as api.example.com or *.example.com
	hostPattern = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*$`)
)

// Mark some editors put at the start of a file of UTF-8, which a manifest is read without
var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

// Checks the text of an extension's manifest, extension.yaml, against the shape of the type the host reads it into and the rules: what an
// install refuses, what it takes otherwise than meant and what is worth knowing, each at its line. The keys a manifest gives that its
// shape has not are said with the nearest key it has
func Check(file string, data []byte, shape *Shape, rules Rules) []Finding {
	c := &checker{file: file, rules: rules}
	if !utf8.Valid(data) {
		c.add(nil, Refused, "%s holds bytes that are not UTF-8, so it can't be read.", file)
		return c.found
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(bytes.TrimPrefix(data, byteOrderMark), &doc); err != nil {
		line := 0
		if m := errorLine.FindStringSubmatch(err.Error()); m != nil {
			line, _ = strconv.Atoi(m[1])
		}
		c.found = append(c.found, Finding{File: file, Line: line, Level: Refused, Text: "It is not YAML icebath can read: " +
			strings.TrimPrefix(strs.Sentence(strs.Line(err.Error())), "yaml: ")})
		return c.found
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		c.add(nil, Refused, "%s holds no mapping of keys, so it is no manifest.", file)
		return c.found
	}
	root := doc.Content[0]
	c.shape(root, shape, "")
	c.values(root)
	slices.SortStableFunc(c.found, func(a, b Finding) int { return a.Line - b.Line })
	return c.found
}

// Findings of one manifest as they are made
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

// Node an alias stands for, the node itself for any other
func target(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		return node.Alias
	}
	return node
}

// Checks a node against its shape: a kind of node it takes, and keys it has; what is under it in turn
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
			if !ok {
				said := fmt.Sprintf("%s has the key %s, which icebath does not read, so it is left out.", strs.Capital(named), key.Value)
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

// What a node of the shape must be, in words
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

// Value of a key of a mapping node, nil when it has none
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

// Text of a scalar node, trimmed; empty for none or another kind
func text(node *yaml.Node) string {
	node = target(node)
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return ""
	}
	return strings.TrimSpace(node.Value)
}

// Words of a node that is text or a list of text, each with its node, empty ones left out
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

// Items of a list node, none for another kind
func items(node *yaml.Node) []*yaml.Node {
	node = target(node)
	if node == nil || node.Kind != yaml.SequenceNode {
		return nil
	}
	return node.Content
}

// Whether a path names something inside the extension's folder
func local(name string) bool {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(name)))
	return clean != "." && filepath.IsLocal(clean)
}

// The checks of the values of the manifest's keys, each finding at the line of what it is about
func (c *checker) values(root *yaml.Node) {
	r := c.rules
	if format := text(get(root, "format")); format != "" {
		if n, err := strconv.Atoi(format); err != nil || n > r.Format {
			c.add(get(root, "format"), Refused, "The manifest is of format %s, and this icebath reads %d at most.", format, r.Format)
		}
	}
	name := text(get(root, "name"))
	switch {
	case name == "":
		c.add(root, Refused, "The manifest has no name. Name the extension with lower case letters, digits, - and _.")
	case r.Name != nil && !r.Name(name):
		c.add(get(root, "name"), Refused, "The name %s can't be used. Use lower case letters, digits, - and _, 64 at most, and no name of "+
			"a setting of extensions.", name)
	}
	if text(get(root, "title")) == "" {
		c.add(root, Noted, "It has no title, so people read it by its name.")
	}
	switch version := text(get(root, "version")); {
	case version == "":
		c.add(root, Warned, "It has no version, so its page and its updates say none.")
	case !versionLike.MatchString(version):
		c.add(get(root, "version"), Warned, "The version %s is no version icebath compares, such as 1.2.0.", strs.Typed(version))
	}
	if text(get(root, "description")) == "" {
		c.add(root, Warned, "It has no description, so the catalog, its review and its page say nothing of what it does.")
	}
	if needs := text(get(root, "icebath")); needs != "" {
		bare := strings.TrimSpace(strings.TrimPrefix(needs, ">="))
		switch {
		case strings.ContainsAny(bare, ",<>=!~^ "):
			c.add(get(root, "icebath"), Warned, "icebath reads the version it needs as one version, or >= one, not %s.", strs.Typed(needs))
		case !versionLike.MatchString(bare):
			c.add(get(root, "icebath"), Warned, "%s is no version of icebath.", strs.Typed(needs))
		case r.Version != "" && r.Version != "dev" && strs.CompareVersions(bare, r.Version) > 0:
			c.add(get(root, "icebath"), Refused, "It needs icebath %s, newer than this one, %s.", bare, r.Version)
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
			c.add(nodes[i], Warned, "It works with %s, which is no name of an extension.", strs.Typed(other))
		}
	}
}

// The form of the extension's code, what starts it and its limits
func (c *checker) code(root *yaml.Node) {
	runtime := strings.ToLower(text(get(root, "runtime")))
	entry, nodes := words(get(root, "entry"))
	switch {
	case runtime == "" && len(entry) == 1 && strings.HasSuffix(strings.ToLower(entry[0]), ".wasm"):
		runtime = "wasm"
		c.add(nodes[0], Noted, "It names no runtime, so its entry %s runs as a wasm module.", entry[0])
	case runtime == "" && len(entry) > 0:
		runtime = "program"
		c.add(nodes[0], Noted, "It names no runtime, so its entry %s runs as a program of this computer.", entry[0])
	}
	switch {
	case runtime != "" && runtime != "program" && runtime != "wasm":
		c.add(get(root, "runtime"), Refused, "It runs as %s. icebath runs extensions as a program or a wasm module.", runtime)
	case runtime != "" && !slices.Contains(c.rules.Runtimes, runtime):
		c.add(get(root, "runtime"), Refused, "It runs as %s, which this build of icebath can't run.", runtime)
	}
	switch {
	case runtime != "" && len(entry) == 0:
		c.add(root, Refused, "It runs as %s but has no entry naming what starts it.", runtime)
	case runtime == "wasm" && len(entry) != 1:
		c.add(get(root, "entry"), Refused, "It runs as wasm, which takes one entry: the module file inside its folder.")
	case len(entry) > 0 && !local(entry[0]):
		c.add(nodes[0], Refused, "Its entry %s must be a file inside its folder.", entry[0])
	}
	adds := get(root, "adds")
	tools, _ := words(get(adds, "tools"))
	hooks, _ := words(get(adds, "hooks"))
	if runtime == "" && len(tools)+len(hooks) > 0 {
		c.add(adds, Refused, "It says it adds tools or hooks but has no code to run them.")
	}
	limits := get(root, "limits")
	if memory := text(get(limits, "memory_mb")); memory != "" {
		if n, err := strconv.Atoi(memory); err != nil || n < 16 || n > 4096 {
			c.add(get(limits, "memory_mb"), Refused, "limits.memory_mb is %s. It must be a number from 16 to 4096.", memory)
		}
	}
	if seconds := text(get(limits, "call_seconds")); seconds != "" {
		if n, err := strconv.Atoi(seconds); err != nil || n < 0 {
			c.add(get(limits, "call_seconds"), Refused, "limits.call_seconds is %s. It must be a whole number of seconds, 0 for the default.",
				seconds)
		}
	}
}

// Folders and files of the extension's own folder the manifest names
func (c *checker) folders(root *yaml.Node) {
	for _, key := range []string{"skills", "styles", "locales"} {
		names, nodes := words(get(root, key))
		for i, name := range names {
			if !local(name) {
				c.add(nodes[i], Refused, "%s names %s, which must be inside its folder.", strs.Capital(key), name)
			}
		}
	}
}

// Slash commands of prompts the manifest ships
func (c *checker) commands(root *yaml.Node) {
	seen := map[string]bool{}
	for _, item := range items(get(root, "commands")) {
		name := strings.TrimPrefix(text(get(item, "name")), "/")
		switch {
		case !commandName.MatchString(name):
			c.add(item, Refused, "The command %s can't be used. Name it with lower case letters, digits, - and _.", strs.Typed(name))
		case text(get(item, "prompt")) == "":
			c.add(item, Refused, "The command %s has no prompt to send.", name)
		case seen[name]:
			c.add(item, Warned, "The command %s is given twice, so the first stands.", name)
		}
		if text(get(item, "about")) == "" && name != "" {
			c.add(item, Noted, "The command %s says nothing of what it does under about, so /help shows a general line.", name)
		}
		seen[name] = true
	}
}

// Scheduled jobs the manifest offers and their slots
func (c *checker) jobs(root *yaml.Node) {
	seen := map[string]bool{}
	for _, item := range items(get(root, "jobs")) {
		name := text(get(item, "name"))
		skills, _ := words(get(item, "skills"))
		switch {
		case !commandName.MatchString(name):
			c.add(item, Refused, "The job %s can't be used. Name it with lower case letters, digits, - and _.", strs.Typed(name))
		case text(get(item, "schedule")) == "":
			c.add(item, Refused, "The job %s has no schedule.", name)
		case text(get(item, "prompt")) == "" && len(skills) == 0:
			c.add(item, Refused, "The job %s has neither a prompt nor skills to run.", name)
		case seen[name]:
			c.add(item, Warned, "The job %s is given twice.", name)
		}
		seen[name] = true
		declared := map[string]bool{}
		for _, node := range items(get(item, "slots")) {
			named := text(get(node, "name"))
			kind := strs.Filled(text(get(node, "kind")), "text")
			switch {
			case !slotName.MatchString(named):
				c.add(node, Refused, "The job %s has a slot %s that can't be used. Name it with lower case letters and _.", name,
					strs.Typed(named))
			case !slices.Contains(c.rules.Slots, kind):
				c.add(get(node, "kind"), Refused, "The slot %s of the job %s is of the kind %s, which is none of %s.", named, name, kind,
					strs.Or(c.rules.Slots))
			}
			declared[named] = true
		}
		used := map[string]bool{}
		for _, m := range slotUse.FindAllStringSubmatch(text(get(item, "schedule"))+" "+text(get(item, "prompt")), -1) {
			used[m[1]] = true
		}
		for _, slot := range slices.Sorted(maps.Keys(used)) {
			if !declared[slot] {
				c.add(item, Warned, "The job %s names {%s} in its schedule or prompt, which none of its slots fills.", name, slot)
			}
		}
		for _, slot := range slices.Sorted(maps.Keys(declared)) {
			if slot != "" && !used[slot] {
				c.add(item, Noted, "The slot %s of the job %s is named in neither its schedule nor its prompt.", slot, name)
			}
		}
	}
}

// The settings the manifest declares: their names, types, defaults, options and copy
func (c *checker) settings(root *yaml.Node, extension string) {
	seen := map[string]bool{}
	section := strs.Filled(text(get(root, "title")), extension)
	for _, item := range items(get(root, "settings")) {
		key := text(get(item, "key"))
		switch {
		case !config.Named(key) || slices.Contains(c.rules.Reserved, key):
			c.add(item, Refused, "The setting %s can't be used. Use lower case letters, digits, - and _, and a name other than %s.",
				strs.Typed(key), strs.Or(c.rules.Reserved))
			continue
		case seen[key]:
			c.add(item, Warned, "The setting %s is declared twice, so the last stands.", key)
		}
		seen[key] = true
		kind, known := settingTypes[strings.ToLower(text(get(item, "type")))]
		if !known {
			c.add(get(item, "type"), Warned, "The setting %s is of the type %s, which icebath does not know, so it is taken as text. It takes "+
				"toggle, number, decimal, list, duration, secret or text.", key, text(get(item, "type")))
			kind = "text"
		}
		if node := get(item, "default"); node != nil && node.Tag != "!!null" {
			if why := defaulted(kind, node); why != "" {
				c.add(node, Warned, "The default of the setting %s %s, so it starts as nothing.", key, why)
			}
		}
		if options := items(get(item, "options")); len(options) > 0 && kind != "text" {
			c.add(get(item, "options"), Warned, "The setting %s gives options, which only a setting of text takes.", key)
		}
		switch split := strings.ToLower(strings.TrimSpace(text(get(item, "split")))); {
		case split == "":
		case kind != "list":
			c.add(get(item, "split"), Warned, "The setting %s says how it splits, which only a list does.", key)
		case !slices.Contains(config.SplitNames, split):
			c.add(get(item, "split"), Warned, "The setting %s splits as %s, which icebath does not know, so it splits into words. It takes %s.",
				key, split, strs.Or(config.SplitNames))
		}
		title := text(get(item, "title"))
		if title == "" {
			c.add(item, Noted, "The setting %s has no title, so people read its key.", key)
			title = key
		}
		for _, problem := range Copy(title, strs.Sentence(text(get(item, "about"))), text(get(item, "help")), section) {
			c.add(item, Warned, "The copy of the setting %s: %s", key, problem)
		}
		for _, option := range items(get(item, "options")) {
			if option.Kind != yaml.MappingNode {
				continue
			}
			for _, problem := range OptionCopy(strs.Filled(text(get(option, "title")), text(get(option, "value"))), text(get(option, "about"))) {
				c.add(option, Warned, "The copy of an option of the setting %s: %s", key, problem)
			}
		}
		names, nodes := words(get(item, "env"))
		for i, name := range names {
			if !config.EnvName(name) {
				c.add(nodes[i], Refused, "The setting %s reads the variable %s, which can't be the name of one.", key, strs.Typed(name))
			}
		}
	}
}

// Why the default of a setting of the kind is none it takes, empty when it is one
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
			return "is no list"
		}
		return ""
	case "duration":
		var seconds int
		if err = node.Decode(&seconds); err != nil {
			return "is no whole number of seconds"
		}
		return ""
	default:
		if node.Kind != yaml.ScalarNode {
			return "is no text"
		}
		return ""
	}
	if err != nil {
		return "is no " + map[string]string{"toggle": "true or false", "number": "whole number", "decimal": "number"}[kind]
	}
	return ""
}

// What the grants of the manifest name: kinds and requests against those of this build, paths against the folders they may start with,
// and hosts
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
				c.add(nodes[i], Refused, "It grants the %s %s, which can't be the name of one. Use lower case letters, digits, - and _.",
					field.what, strs.Typed(word))
			case !slices.Contains(field.known, word):
				said := fmt.Sprintf("It grants the %s %s, which this icebath has none of, so the grant reaches nothing.", field.what, word)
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
				c.add(nodes[i], Warned, "It grants %s of %s, which is no whole path, so every request of it is refused. Start it with /, ~ "+
					"or one of %s.", key, p, strs.And(c.rules.Roots))
			case p == "/" || p == "~" || p == "~/":
				c.add(nodes[i], Warned, "It grants %s of %s, every file there: grant the folders it needs alone.", key, p)
			}
		}
	}
	hosts, nodes := words(get(grants, "net"))
	for i, host := range hosts {
		switch {
		case host == "*":
			c.add(nodes[i], Warned, "It grants every host of the web: name the hosts it reaches, such as api.example.com.")
		case !hostPattern.MatchString(host):
			c.add(nodes[i], Warned, "It grants the host %s, which is no host name, so it reaches nothing. Name a host such as "+
				"api.example.com or *.example.com, without a scheme or a path.", strs.Typed(host))
		}
	}
}

// Variables the manifest names: those it needs, those it reads when set and those its grants name
func (c *checker) variables(root *yaml.Node) {
	check := func(name string, node *yaml.Node) {
		switch {
		case !config.EnvName(name):
			c.add(node, Refused, "It names %s as a variable, which can't be the name of one. Use letters, digits and _, not starting with a "+
				"digit.", strs.Typed(name))
		case !upperSnake.MatchString(name):
			c.add(node, Warned, "It names the variable %s, which is not in capitals with _ as variables are written, such as MY_API_KEY.", name)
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

// MCP servers the manifest ships: each starts a command or is reached at an address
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
			c.add(servers.Content[i], Warned, "The MCP server %s names neither a command nor a url, so it can't start.", name)
		case address != "" && !strings.HasPrefix(address, "https://") && !strings.HasPrefix(address, "http://"):
			c.add(get(server, "url"), Warned, "The MCP server %s is at %s, which is no http or https address.", name, address)
		case address != "" && strings.HasPrefix(address, "http://"):
			c.add(get(server, "url"), Noted, "The MCP server %s is reached over plain http, which others on the way can read.", name)
		}
	}
}

// Copy rules every setting's words keep to, as the settings of icebath do: what is wrong with the title, the about and the help of a
// setting of the section, one sentence each, none when nothing is
func Copy(title, about, help, section string) []string {
	var out []string
	switch {
	case len(title) > 28:
		out = append(out, fmt.Sprintf("its title is %d characters long, over 28.", len(title)))
	case len(strings.Fields(title)) > 4:
		out = append(out, "its title is more than four words.")
	}
	if section != "" && strings.HasPrefix(strings.ToLower(title), strings.ToLower(section)+" ") {
		out = append(out, "its title repeats the title of the extension.")
	}
	out = append(out, banned("title", title)...)
	switch {
	case about == "":
		out = append(out, "it says nothing of what it does under about.")
	case len(about) > 90:
		out = append(out, fmt.Sprintf("its about is %d characters long, over 90.", len(about)))
	}
	out = append(out, banned("about", about)...)
	switch {
	case len(help) > 200:
		out = append(out, fmt.Sprintf("its help is %d characters long, over 200.", len(help)))
	case help != "" && !strings.HasSuffix(help, ".") && !strings.HasSuffix(help, "?"):
		out = append(out, "its help does not end with a period or a question mark.")
	}
	return out
}

// Copy rules of an option of a setting: what is wrong with its title and its about, one sentence each
func OptionCopy(title, about string) []string {
	var out []string
	if len(title) > 24 {
		out = append(out, fmt.Sprintf("the title %s is %d characters long, over 24.", strs.Typed(title), len(title)))
	}
	if len(about) > 70 {
		out = append(out, fmt.Sprintf("the about of %s is %d characters long, over 70.", title, len(about)))
	}
	if strings.HasSuffix(about, ".") {
		out = append(out, "the about of "+title+" ends with a period.")
	}
	return append(out, banned("about of "+title, about)...)
}

// Words the copy of settings never holds, each with what to say of it
var bannedWords = []struct {
	pattern *regexp.Regexp
	said    string
}{
	{regexp.MustCompile(`;`), "a semicolon"}, {regexp.MustCompile(`\bits\b`), "the word its"},
	{regexp.MustCompile(`\bbackend`), "the word backend"}, {regexp.MustCompile(`\bsurface`), "the word surface"},
	{regexp.MustCompile(`one-shot|oneshot`), "the word one-shot"}, {regexp.MustCompile(`\bIcebath\b`), "Icebath, which is written icebath"},
	{regexp.MustCompile(`\bpicture`), "the word picture"}, {regexp.MustCompile(`\bdirector(y|ies)\b`), "the word directory, which is folder"},
	{regexp.MustCompile(`\blog ?in\b|\blogins?\b`), "the word login, which is sign in"}, {regexp.MustCompile(`summaris`), "summarise"},
	{regexp.MustCompile(`\bturns?\b`), "the word turn"}, {regexp.MustCompile(`\bconversation`), "the word conversation"},
	{regexp.MustCompile(`\bempty\b`), "the word empty"}, {regexp.MustCompile(`\b0 for\b|zero or less`), "words of zero"},
	{regexp.MustCompile(`\bunset\b`), "the word unset"}, {regexp.MustCompile(`\bplatform`), "the word platform"},
	{regexp.MustCompile(`\bendpoint`), "the word endpoint"}, {regexp.MustCompile(`\bLLM\b`), "LLM"},
	{regexp.MustCompile(`\(.*\)`), "parentheses"}, {regexp.MustCompile(`\bassistant\b`), "the word assistant"},
	{regexp.MustCompile(`\bTUI\b`), "TUI"}, {regexp.MustCompile(`\bgateway`), "the word gateway"},
	{regexp.MustCompile(`[a-z_]+_[a-z_]+`), "an identifier with an underscore"},
}

// What of the words the copy never holds the text holds, a sentence each
func banned(what, text string) []string {
	var out []string
	for _, word := range bannedWords {
		if word.pattern.MatchString(text) {
			out = append(out, "its "+what+" holds "+word.said+".")
		}
	}
	return out
}

// The known word nearest the word, as a person mistypes one: two edits away at most, or one that starts the same; empty when none is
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

// Edits that turn one word into the other: letters added, taken away or changed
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
