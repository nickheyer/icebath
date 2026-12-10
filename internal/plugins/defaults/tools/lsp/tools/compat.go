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

// removed describes a compilerOptions value deprecated in TypeScript 6 and removed in TypeScript 7.
type removed struct {
	any   bool
	texts []string
	flags []bool
}

// Compiler options removed in TypeScript 7, keyed by compilerOptions name.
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

// Maximum tsconfig files inspected before falling back to TypeScript 6.
const maxConfigs = 16

// Package export/import conditions matched alongside "default" when resolving tsconfig extends.
var configConditions = []string{"require", "types", "node"}

// Maximum package import resolution depth.
const maxHops = 8

// UTF-8 byte order mark prefix.
const byteOrderMark = "\xef\xbb\xbf"

// stamp records file metadata at the time a compatibility check inspected it.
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

// holds reports whether the file metadata still matches the recorded stamp.
func (s stamp) holds() bool {
	now, _ := stampOf(s.path)
	return now.exists == s.exists && now.size == s.size && now.mod.Equal(s.mod) && now.kind == s.kind
}

// consulted records stamps for every path inspected during a compatibility check.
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

// pyTruthy reports whether a value is truthy under Python semantics.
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

// jsTruthy reports whether a package.json value is truthy under JavaScript semantics.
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

// pySpace reports whether r is whitespace under Python's str.isspace.
func pySpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// stripJSONC removes comments and trailing commas from JSONC while preserving string literals.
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

// readTSConfig parses a tsconfig.json or jsconfig.json file as a JSON object.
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
		return nil, errors.New(path + " contains multiple JSON values")
	}
	object, ok := data.(map[string]any)
	if !ok {
		return nil, errors.New(path + " is not an object")
	}
	return object, nil
}

// pathSpec reports whether an extends specifier is a filesystem path rather than a package name.
func pathSpec(spec string) bool {
	return strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") || filepath.IsAbs(spec) ||
		runtime.GOOS == "windows" && strings.HasPrefix(spec, `\`)
}

// joined resolves a config path relative to here, preserving the volume on drive-relative Windows paths.
func joined(here, p string) string {
	switch {
	case filepath.IsAbs(p):
		return filepath.Clean(p)
	case strings.HasPrefix(p, "/") || runtime.GOOS == "windows" && strings.HasPrefix(p, `\`):
		return filepath.Clean(filepath.VolumeName(here) + p)
	}
	return filepath.Join(here, p)
}

// extendsPaths returns the resolved file paths from a config's extends and references fields.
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
				return nil, errors.New(config + ": extends must be a path or a list of paths")
			}
			specs = append(specs, spec)
		}
	default:
		if pyTruthy(v) {
			return nil, errors.New(config + ": extends must be a path or a list of paths")
		}
	}
	var references []any
	if v := data["references"]; pyTruthy(v) {
		list, ok := v.([]any)
		if !ok {
			return nil, errors.New(config + ": references must be a list")
		}
		references = list
	}
	var found []string
	for _, spec := range specs {
		if !pathSpec(spec) {
			path := c.packageConfig(here, spec)
			if path == "" {
				return nil, errors.New(config + ": extended package " + spec + " is not installed")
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

// usesRemovedOption reports whether compilerOptions uses any option removed in TypeScript 7.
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

// needsTypeScript6 reports whether root requires TypeScript 6 due to removed compilerOptions, unreadable configs, or exceeding maxConfigs, returning all inspected stamps.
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

// configuresPyright reports whether root configures pyright/basedpyright without ty, returning all inspected stamps.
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

// object stores JSON object keys in JavaScript property iteration order (array indices first, then insertion order).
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

// indexKey reports whether key is a valid JavaScript array index.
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

// decodeOrdered decodes a JSON value into ordered objects, keeping the last value for duplicate keys.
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

// manifest reads package.json in dir, returning an empty object on parse error or nil if missing.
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

// scope finds the nearest enclosing directory containing package.json.
func (c *consulted) scope(here string) (string, *object) {
	for _, dir := range walkUp(here) {
		if fields := c.manifest(dir); fields != nil {
			return dir, fields
		}
	}
	return "", nil
}

// packageName splits a package specifier into its package name and subpath.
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

// packageConfig resolves a package-based tsconfig extends specifier from here.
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

// fromImports resolves a #-prefixed specifier via the nearest package.json imports map.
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

// fromSelf resolves a self-referencing package specifier via the nearest package.json exports map.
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

// fromModules resolves a package specifier within a node_modules directory.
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

// configFile checks whether candidate or candidate.json exists as a regular file.
func (c *consulted) configFile(candidate string) string {
	if strings.HasSuffix(candidate, ".json") && c.isFile(candidate) {
		return candidate
	}
	if c.isFile(candidate + ".json") {
		return candidate + ".json"
	}
	return ""
}

// configFolder resolves the tsconfig file inside a package directory.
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

// dotted reports whether every key in o starts with a dot (when every is true) or none does.
func dotted(o *object, every bool) bool {
	for _, k := range o.keys {
		if strings.HasPrefix(k, ".") != every {
			return false
		}
	}
	return true
}

// fromExports resolves a subpath against a package.json exports entry.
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

// comparePatternKeys orders exports/imports keys by specificity (longest prefix before '*', exact before wildcard, longer key first).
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

// lookup matches name against an exports or imports mapping.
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

// forbiddenPart reports whether a path segment is disallowed in an exports/imports target.
func forbiddenPart(part string) bool { return part == ".." || part == "." || part == "node_modules" }

// target resolves an exports/imports target value to a .json config file.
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
