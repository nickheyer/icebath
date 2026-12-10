package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

// A compilerOptions key TypeScript 7 removed: with any value, or with one of the texts, lower case, or one of the flags
type removed struct {
	any   bool
	texts []string
	flags []bool
}

// Options TypeScript 6 deprecated and TypeScript 7 removed, by their compilerOptions key
var removedInTS7 = map[string]removed{
	"baseUrl":                      {any: true},
	"outFile":                      {any: true},
	"downlevelIteration":           {any: true},
	"ignoreDeprecations":           {any: true},
	"target":                       {texts: []string{"es3", "es5"}},
	"moduleResolution":             {texts: []string{"node", "node10", "classic"}},
	"module":                       {texts: []string{"amd", "umd", "system", "none"}},
	"esModuleInterop":              {flags: []bool{false}},
	"allowSyntheticDefaultImports": {flags: []bool{false}},
	"alwaysStrict":                 {flags: []bool{false}},
}

// Configuration files one verdict reads at most, past which the project counts as needing TypeScript 6
const maxConfigs = 16

// Conditions TypeScript matches, beside default, in the exports and imports of a package an extends names
var configConditions = []string{"require", "types", "node"}

// How deep imports that name other packages lead before a resolution gives up
const maxHops = 8

// UTF-8 byte order mark, which a file may start with
const byteOrderMark = "\xef\xbb\xbf"

// A path as it stood when a verdict looked at it
type stamp struct {
	path   string
	size   int64
	mod    time.Time
	kind   fs.FileMode
	exists bool
}

func stampOf(path string) (stamp, fs.FileInfo) {
	info, err := os.Stat(path)
	if err != nil {
		return stamp{path: path}, nil
	}
	return stamp{path: path, size: info.Size(), mod: info.ModTime(), kind: info.Mode().Type(), exists: true}, info
}

// Whether the path still stands as it did
func (s stamp) holds() bool {
	now, _ := stampOf(s.path)
	return now.exists == s.exists && now.size == s.size && now.mod.Equal(s.mod) && now.kind == s.kind
}

// Every path a verdict on a project read or looked for, each as it stood just before, so a file changed while it was read shows as changed
type consulted struct {
	seen []stamp
	hops int
}

func (c *consulted) stat(path string) fs.FileInfo {
	s, info := stampOf(path)
	c.seen = append(c.seen, s)
	return info
}

func (c *consulted) isFile(path string) bool {
	info := c.stat(path)
	return info != nil && info.Mode().IsRegular()
}

func (c *consulted) isDir(path string) bool {
	info := c.stat(path)
	return info != nil && info.IsDir()
}

func (c *consulted) exists(path string) bool { return c.stat(path) != nil }

func (c *consulted) read(path string) ([]byte, error) {
	c.stat(path)
	return os.ReadFile(path)
}

// Whether Python counts a value of a tsconfig or of the settings as true: an empty list or object, an empty text, zero, false and null do
// not
func pyTruthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case int:
		return v != 0
	case int64:
		return v != 0
	case uint64:
		return v != 0
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// Whether JavaScript counts a value of a package.json as true: every list and object does, an empty text, zero, false and null do not
func jsTruthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	}
	return true
}

// Whether a rune is white space as Python's str.isspace sees it, which takes the four ASCII separators beside what Go takes
func pySpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// JSON of tsconfig's JSONC: comments and a comma before a closing bracket left out, everything inside strings kept
func stripJSONC(text string) string {
	out := make([]byte, 0, len(text))
	inString := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inString:
			out = append(out, c)
			if c == '\\' && i+1 < len(text) {
				out = append(out, text[i+1])
				i++
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
			out = append(out, c)
		case strings.HasPrefix(text[i:], "//"):
			end := strings.IndexByte(text[i:], '\n')
			if end < 0 {
				return string(out)
			}
			i += end - 1
		case strings.HasPrefix(text[i:], "/*"):
			end := strings.Index(text[i+2:], "*/")
			if end < 0 {
				return string(out)
			}
			i += 2 + end + 1
		case c == '}' || c == ']':
			for len(out) > 0 {
				r, size := utf8.DecodeLastRune(out)
				if !pySpace(r) {
					break
				}
				out = out[:len(out)-size]
			}
			if len(out) > 0 && out[len(out)-1] == ',' {
				out = out[:len(out)-1]
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return string(out)
}

// A tsconfig or jsconfig file as one JSON object, a UTF-8 byte order mark left out
func (c *consulted) readTSConfig(path string) (map[string]any, error) {
	raw, err := c.read(path)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		return nil, errors.New(path + " is not UTF-8")
	}
	dec := json.NewDecoder(strings.NewReader(stripJSONC(strings.TrimPrefix(string(raw), byteOrderMark))))
	dec.UseNumber()
	var data any
	if err := dec.Decode(&data); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New(path + " holds more than one JSON value")
	}
	object, ok := data.(map[string]any)
	if !ok {
		return nil, errors.New(path + " is not an object")
	}
	return object, nil
}

// Whether a spec of extends is a path rather than a package: it starts with a dot or a slash, or is whole, or on Windows starts with a
// backslash
func pathSpec(spec string) bool {
	return strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") || filepath.IsAbs(spec) ||
		runtime.GOOS == "windows" && strings.HasPrefix(spec, `\`)
}

// Path a configuration names, against the folder of the file naming it. A path rooted without a volume stays on the volume of that folder
func joined(here, p string) string {
	switch {
	case filepath.IsAbs(p):
		return filepath.Clean(p)
	case strings.HasPrefix(p, "/") || runtime.GOOS == "windows" && strings.HasPrefix(p, `\`):
		return filepath.Clean(filepath.VolumeName(here) + p)
	}
	return filepath.Join(here, p)
}

// Files a configuration extends, then those it references: a folder stands for its tsconfig.json, a path that is not there and does not end
// in .json for the one that does, and a package for the file TypeScript resolves it to. An error for extends that is not a path or a list
// of them, references that are not a list, or a package found nowhere
func (c *consulted) extendsPaths(config string, data map[string]any) ([]string, error) {
	here := filepath.Dir(config)
	var specs []string
	switch v := data["extends"].(type) {
	case string:
		if v != "" {
			specs = []string{v}
		}
	case []any:
		for _, item := range v {
			spec, ok := item.(string)
			if !ok {
				return nil, errors.New(config + ": extends is not a path or a list of paths")
			}
			specs = append(specs, spec)
		}
	default:
		if pyTruthy(v) {
			return nil, errors.New(config + ": extends is not a path or a list of paths")
		}
	}
	var references []any
	if v := data["references"]; pyTruthy(v) {
		list, ok := v.([]any)
		if !ok {
			return nil, errors.New(config + ": references is not a list")
		}
		references = list
	}
	var found []string
	for _, spec := range specs {
		if !pathSpec(spec) {
			path := c.packageConfig(here, spec)
			if path == "" {
				return nil, errors.New(config + ": the package " + spec + " it extends is not installed")
			}
			found = append(found, path)
			continue
		}
		path := joined(here, spec)
		if c.isDir(path) {
			path = filepath.Join(path, "tsconfig.json")
		} else if !strings.HasSuffix(path, ".json") && !c.exists(path) {
			path += ".json"
		}
		found = append(found, path)
	}
	for _, ref := range references {
		entry, ok := ref.(map[string]any)
		if !ok {
			continue
		}
		p, ok := entry["path"].(string)
		if !ok {
			continue
		}
		path := joined(here, p)
		if c.isDir(path) {
			path = filepath.Join(path, "tsconfig.json")
		}
		found = append(found, path)
	}
	return found, nil
}

// Whether compilerOptions set an option TypeScript 7 removed. Only a text or a flag is held against the values a key lost
func usesRemovedOption(options any) bool {
	set, ok := options.(map[string]any)
	if !ok {
		return false
	}
	for key, bad := range removedInTS7 {
		value, present := set[key]
		if !present {
			continue
		}
		if bad.any {
			return true
		}
		switch v := value.(type) {
		case string:
			if slices.Contains(bad.texts, strings.ToLower(v)) {
				return true
			}
		case bool:
			if slices.Contains(bad.flags, v) {
				return true
			}
		}
	}
	return false
}

// Whether the project at the root needs TypeScript 6: its tsconfig.json or jsconfig.json, or a file either extends or references, sets an
// option TypeScript 7 removed, can't be read, or the files are more than one verdict reads. With every path the verdict looked at
func needsTypeScript6(root string) (bool, []stamp) {
	c := &consulted{}
	var pending []string
	for _, name := range []string{"tsconfig.json", "jsconfig.json"} {
		if path := filepath.Join(root, name); c.isFile(path) {
			pending = append(pending, path)
		}
	}
	seen := map[string]bool{}
	for len(pending) > 0 {
		path := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[path] {
			continue
		}
		if len(seen) >= maxConfigs {
			return true, c.seen
		}
		seen[path] = true
		data, err := c.readTSConfig(path)
		if err != nil || usesRemovedOption(data["compilerOptions"]) {
			return true, c.seen
		}
		more, err := c.extendsPaths(path, data)
		if err != nil {
			return true, c.seen
		}
		pending = append(pending, more...)
	}
	return false, c.seen
}

// Whether the project at the root configures pyright and not ty: a pyrightconfig.json, or a pyright or basedpyright table under tool in
// pyproject.toml, with neither a ty.toml nor a ty table there. A pyproject.toml that can't be read counts as configuring pyright. With
// every path the verdict looked at
func configuresPyright(root string) (bool, []stamp) {
	c := &consulted{}
	if c.isFile(filepath.Join(root, "ty.toml")) {
		return false, c.seen
	}
	tool := map[string]any{}
	if pyproject := filepath.Join(root, "pyproject.toml"); c.isFile(pyproject) {
		raw, err := c.read(pyproject)
		if err != nil || !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte(byteOrderMark)) {
			return true, c.seen
		}
		var doc map[string]any
		if err := toml.Unmarshal(raw, &doc); err != nil {
			return true, c.seen
		}
		if table, ok := doc["tool"].(map[string]any); ok {
			tool = table
		}
	}
	if _, ok := tool["ty"]; ok {
		return false, c.seen
	}
	config := c.isFile(filepath.Join(root, "pyrightconfig.json"))
	_, pyright := tool["pyright"]
	_, based := tool["basedpyright"]
	return config || pyright || based, c.seen
}

// A JSON object with its keys in the order JavaScript gives them: index keys in ascending order, then the others as written
type object struct {
	keys   []string
	values map[string]any
}

func (o *object) get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.values[key]
	return v, ok
}

// Whether a key is one JavaScript orders as an array index
func indexKey(key string) bool {
	n, err := strconv.ParseUint(key, 10, 32)
	return err == nil && n < math.MaxUint32 && strconv.FormatUint(n, 10) == key
}

func (o *object) order() []string {
	var indexes, rest []string
	for _, k := range o.keys {
		if indexKey(k) {
			indexes = append(indexes, k)
		} else {
			rest = append(rest, k)
		}
	}
	slices.SortFunc(indexes, func(a, b string) int {
		x, _ := strconv.ParseUint(a, 10, 32)
		y, _ := strconv.ParseUint(b, 10, 32)
		return int(int64(x) - int64(y))
	})
	return append(indexes, rest...)
}

// One JSON value with every object kept as an object, a key written twice holding the last value at the place of the first
func decodeOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok := tok.(type) {
	case json.Delim:
		switch tok {
		case '{':
			o := &object{values: map[string]any{}}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := keyTok.(string)
				value, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				if _, seen := o.values[key]; !seen {
					o.keys = append(o.keys, key)
				}
				o.values[key] = value
			}
			_, err := dec.Token()
			return o, err
		case '[':
			list := []any{}
			for dec.More() {
				value, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, value)
			}
			_, err := dec.Token()
			return list, err
		}
		return nil, errors.New("unexpected " + tok.String())
	}
	return tok, nil
}

// The package.json in a folder as TypeScript reads it: its fields, none when it does not parse, nil when the folder has none
func (c *consulted) manifest(dir string) *object {
	path := filepath.Join(dir, "package.json")
	if !c.isFile(path) {
		return nil
	}
	empty := &object{values: map[string]any{}}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return empty
	}
	dec := json.NewDecoder(strings.NewReader(stripJSONC(strings.TrimPrefix(string(raw), byteOrderMark))))
	dec.UseNumber()
	v, err := decodeOrdered(dec)
	if err != nil {
		return empty
	}
	if o, ok := v.(*object); ok {
		return o
	}
	return empty
}

// Folder of the nearest package.json at or above here, and its fields. Empty when none is found
func (c *consulted) scope(here string) (string, *object) {
	for _, dir := range walkUp(here) {
		if fields := c.manifest(dir); fields != nil {
			return dir, fields
		}
	}
	return "", nil
}

// Name of a package a spec names, and the path inside it, a scoped name taking two parts
func packageName(spec string) (string, string) {
	i := strings.IndexByte(spec, '/')
	if strings.HasPrefix(spec, "@") && i >= 0 {
		if j := strings.IndexByte(spec[i+1:], '/'); j >= 0 {
			i += 1 + j
		} else {
			i = -1
		}
	}
	if i < 0 {
		return spec, ""
	}
	return spec[:i], spec[i+1:]
}

// Configuration file an extends naming a package resolves to, as TypeScript resolves it from the folder of the file that names it: the
// imports of the nearest package for a name starting with #, that package's own name, then each node_modules folder from there up to the
// top. Empty when none holds it
func (c *consulted) packageConfig(here, spec string) string {
	if spec == "" || c.hops >= maxHops {
		return ""
	}
	c.hops++
	defer func() { c.hops-- }()
	if strings.HasPrefix(spec, "#") {
		if found := c.fromImports(here, spec); found != "" {
			return found
		}
	}
	if found := c.fromSelf(here, spec); found != "" {
		return found
	}
	if strings.Contains(spec, ":") {
		return ""
	}
	for _, dir := range walkUp(here) {
		if filepath.Base(dir) == "node_modules" {
			continue
		}
		modules := filepath.Join(dir, "node_modules")
		if !c.isDir(modules) {
			continue
		}
		if found := c.fromModules(modules, spec); found != "" {
			return found
		}
	}
	return ""
}

// A name starting with # through the imports of the nearest package
func (c *consulted) fromImports(here, spec string) string {
	if spec == "#" || strings.HasPrefix(spec, "#/") {
		return ""
	}
	dir, fields := c.scope(here)
	imports, _ := fields.get("imports")
	table, ok := imports.(*object)
	if dir == "" || !ok {
		return ""
	}
	return c.lookup(dir, table, spec, true)
}

// A name the nearest package gives itself, through its exports
func (c *consulted) fromSelf(here, spec string) string {
	dir, fields := c.scope(here)
	exports, _ := fields.get("exports")
	if dir == "" || !jsTruthy(exports) {
		return ""
	}
	value, _ := fields.get("name")
	name, ok := value.(string)
	if !ok {
		return ""
	}
	parts, own := strings.Split(spec, "/"), strings.Split(name, "/")
	if len(own) > len(parts) || !slices.Equal(parts[:len(own)], own) {
		return ""
	}
	sub := "."
	if rest := parts[len(own):]; len(rest) > 0 {
		sub = "./" + strings.Join(rest, "/")
	}
	return c.fromExports(dir, exports, sub)
}

// A package spec inside one node_modules folder: the file or folder it names, or what the exports of its package map it to
func (c *consulted) fromModules(modules, spec string) string {
	name, rest := packageName(spec)
	candidate := filepath.Join(modules, filepath.FromSlash(spec))
	root := filepath.Join(modules, filepath.FromSlash(name))
	info := c.manifest(candidate)
	var rootInfo *object
	if rest != "" && info != nil {
		rootInfo = c.manifest(root)
		if _, has := rootInfo.get("exports"); !has {
			if found := c.configFile(candidate); found != "" {
				return found
			}
			return c.configFolder(candidate, info)
		}
	}
	if rest != "" {
		if rootInfo == nil {
			rootInfo = c.manifest(root)
		}
		info = rootInfo
	}
	if exports, _ := info.get("exports"); jsTruthy(exports) {
		sub := "."
		if rest != "" {
			sub = "./" + rest
		}
		return c.fromExports(root, exports, sub)
	}
	if found := c.configFile(candidate); found != "" {
		return found
	}
	return c.configFolder(candidate, info)
}

// The candidate as a configuration file: as it is when it ends in .json, then with .json added
func (c *consulted) configFile(candidate string) string {
	if strings.HasSuffix(candidate, ".json") && c.isFile(candidate) {
		return candidate
	}
	if c.isFile(candidate + ".json") {
		return candidate + ".json"
	}
	return ""
}

// The candidate as a folder: the file the tsconfig field of its package.json names, then its tsconfig.json
func (c *consulted) configFolder(candidate string, info *object) string {
	if value, _ := info.get("tsconfig"); value != nil {
		if field, ok := value.(string); ok {
			file := filepath.Join(candidate, filepath.FromSlash(field))
			if found := c.configFile(file); found != "" {
				return found
			}
			if found := c.configFile(filepath.Join(file, "tsconfig")); found != "" {
				return found
			}
		}
	}
	return c.configFile(filepath.Join(candidate, "tsconfig"))
}

// Whether every key of the object starts with a dot, or none does
func dotted(o *object, every bool) bool {
	for _, k := range o.keys {
		if strings.HasPrefix(k, ".") != every {
			return false
		}
	}
	return true
}

// A path inside a package through its exports, . for the package itself
func (c *consulted) fromExports(dir string, exports any, sub string) string {
	table, isTable := exports.(*object)
	if sub == "." {
		var main any
		switch {
		case !isTable || dotted(table, false):
			main = exports
		default:
			main, _ = table.get(".")
		}
		if !jsTruthy(main) {
			return ""
		}
		return c.target(dir, main, "", false, false)
	}
	if isTable && dotted(table, true) {
		return c.lookup(dir, table, sub, false)
	}
	return ""
}

// Order of the keys of exports or imports a name is tried against: the longest part before a star first, a key with a star after the same
// one without, then the longer key
func comparePatternKeys(a, b string) int {
	starA, starB := strings.IndexByte(a, '*'), strings.IndexByte(b, '*')
	baseA, baseB := len(a), len(b)
	if starA >= 0 {
		baseA = starA + 1
	}
	if starB >= 0 {
		baseB = starB + 1
	}
	switch {
	case baseA > baseB:
		return -1
	case baseB > baseA:
		return 1
	case starA < 0:
		return 1
	case starB < 0:
		return -1
	case len(a) > len(b):
		return -1
	case len(b) > len(a):
		return 1
	}
	return strings.Compare(a, b)
}

// A name through a table of exports or imports: the key it is, then the first pattern or folder key that takes it
func (c *consulted) lookup(dir string, table *object, name string, imports bool) string {
	if !strings.HasSuffix(name, "/") && !strings.Contains(name, "*") {
		if t, ok := table.get(name); ok {
			return c.target(dir, t, "", false, imports)
		}
	}
	var keys []string
	for _, k := range table.keys {
		if strings.Count(k, "*") == 1 || strings.HasSuffix(k, "/") {
			keys = append(keys, k)
		}
	}
	slices.SortStableFunc(keys, comparePatternKeys)
	for _, k := range keys {
		t, _ := table.get(k)
		star := strings.IndexByte(k, '*')
		trailer := star >= 0 && !strings.HasSuffix(k, "*")
		switch {
		case trailer && strings.HasPrefix(name, k[:star]) && strings.HasSuffix(name, k[star+1:]) && len(name) >= len(k)-1:
			return c.target(dir, t, name[star:len(name)-(len(k)-star-1)], true, imports)
		case strings.HasSuffix(k, "*") && strings.HasPrefix(name, k[:len(k)-1]):
			return c.target(dir, t, name[len(k)-1:], true, imports)
		case strings.HasPrefix(name, k):
			return c.target(dir, t, name[len(k):], false, imports)
		}
	}
	return ""
}

// Whether a part of a path is one a target of exports or imports may not hold
func forbiddenPart(part string) bool { return part == ".." || part == "." || part == "node_modules" }

// The configuration file a target of exports or imports leads to: a path inside the package ending in .json, the first of a list that
// resolves, the first condition TypeScript matches that resolves, or for imports a package resolved from the package's folder
func (c *consulted) target(dir string, t any, sub string, pattern, imports bool) string {
	switch t := t.(type) {
	case string:
		if !pattern && sub != "" && !strings.HasSuffix(t, "/") {
			return ""
		}
		if !strings.HasPrefix(t, "./") {
			if imports && !strings.HasPrefix(t, "../") && !strings.HasPrefix(t, "/") && !filepath.IsAbs(t) {
				name := t + sub
				if pattern {
					name = strings.ReplaceAll(t, "*", sub)
				}
				return c.packageConfig(dir, name)
			}
			return ""
		}
		if slices.ContainsFunc(strings.Split(t, "/")[1:], forbiddenPart) || slices.ContainsFunc(strings.Split(sub, "/"), forbiddenPart) {
			return ""
		}
		resolved := t + sub
		if pattern {
			resolved = strings.ReplaceAll(t, "*", sub)
		}
		final := filepath.Join(dir, filepath.FromSlash(resolved))
		if strings.HasSuffix(final, ".json") && c.isFile(final) {
			return final
		}
		return ""
	case []any:
		for _, item := range t {
			if found := c.target(dir, item, sub, pattern, imports); found != "" {
				return found
			}
		}
	case *object:
		for _, condition := range t.order() {
			if condition != "default" && !slices.Contains(configConditions, condition) {
				continue
			}
			if found := c.target(dir, t.values[condition], sub, pattern, imports); found != "" {
				return found
			}
		}
	}
	return ""
}
