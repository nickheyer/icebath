package guard

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"go/version"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// goMod stores parsed module metadata, requirements, and replacements from go.mod.
type goMod struct {
	path, goVersion string
	require         map[string]string
	replace         map[string]replacement
}

// replacement describes a local directory or versioned module replacement in go.mod.
type replacement struct {
	path, version string
}

// readGoMod parses go.mod from the module root.
func readGoMod(root string) (*goMod, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, err
	}
	m := &goMod{require: map[string]string{}, replace: map[string]replacement{}}
	block := ""
	for _, line := range strings.Split(string(data), "\n") {
		if at := strings.Index(line, "//"); at >= 0 {
			line = line[:at]
		}
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
		case block != "" && fields[0] == ")":
			block = ""
		case block != "":
			m.directive(block, fields)
		case len(fields) == 2 && fields[1] == "(":
			block = fields[0]
		default:
			m.directive(fields[0], fields[1:])
		}
	}
	if m.path == "" {
		return nil, errors.New("go.mod is missing a module directive")
	}
	return m, nil
}

// directive processes a single parsed go.mod statement.
func (m *goMod) directive(verb string, args []string) {
	for i, arg := range args {
		if unquoted, err := strconv.Unquote(arg); err == nil {
			args[i] = unquoted
		}
	}
	switch verb {
	case "module":
		if len(args) > 0 {
			m.path = args[0]
		}
	case "go":
		if len(args) > 0 {
			m.goVersion = args[0]
		}
	case "require":
		if len(args) >= 2 {
			m.require[args[0]] = args[1]
		}
	case "replace":
		arrow := slices.Index(args, "=>")
		if arrow < 1 || arrow+1 >= len(args) {
			return
		}
		from := args[0]
		if arrow == 2 {
			from += "@" + args[1]
		}
		to := replacement{path: args[arrow+1]}
		if arrow+2 < len(args) {
			to.version = args[arrow+2]
		}
		m.replace[from] = to
	}
}

// dirOf locates the directory for importPath across required modules, matching longest prefix first.
func (m *goMod) dirOf(importPath, root, cache string) (string, error) {
	var modules []string
	for module := range m.require {
		if importPath == module || strings.HasPrefix(importPath, module+"/") {
			modules = append(modules, module)
		}
	}
	if len(modules) == 0 {
		return "", fmt.Errorf("no required module in go.mod provides %s", importPath)
	}
	slices.SortFunc(modules, func(a, b string) int { return len(b) - len(a) })
	var tried []string
	for _, module := range modules {
		dir, err := m.moduleDir(module, root, cache)
		if err != nil {
			tried = append(tried, err.Error())
			continue
		}
		dir = filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(importPath, module), "/")))
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir, nil
		}
		tried = append(tried, dir+" is missing")
	}
	return "", fmt.Errorf("%s not found in any required module: %s", importPath, strings.Join(tried, ", "))
}

// moduleDir resolves the local directory for a required module, applying replace directives.
func (m *goMod) moduleDir(module, root, cache string) (string, error) {
	v := m.require[module]
	to, ok := m.replace[module+"@"+v]
	if !ok {
		to, ok = m.replace[module]
	}
	if ok && to.version == "" {
		if filepath.IsAbs(to.path) {
			return to.path, nil
		}
		return filepath.Join(root, filepath.FromSlash(to.path)), nil
	}
	if ok {
		module, v = to.path, to.version
	}
	if cache == "" {
		return "", errors.New("missing Go module cache directory")
	}
	return filepath.Join(cache, filepath.FromSlash(escaped(module)+"@"+escaped(v))), nil
}

// escaped encodes uppercase letters with leading '!' for Go module cache paths.
func escaped(s string) string {
	var b strings.Builder
	for _, r := range s {
		if 'A' <= r && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// goEnv returns a Go environment setting from process env or the go/env config file.
func goEnv(name string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	file := os.Getenv("GOENV")
	if file == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return ""
		}
		file = filepath.Join(dir, "go", "env")
	}
	if file == "off" {
		return ""
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || key != name {
			continue
		}
		if unquoted, err := strconv.Unquote(value); err == nil {
			return unquoted
		}
		return value
	}
	return ""
}

// moduleCache returns the GOMODCACHE or GOPATH/pkg/mod directory, or "" if unavailable.
func moduleCache() string {
	if dir := goEnv("GOMODCACHE"); dir != "" {
		return dir
	}
	gopath := goEnv("GOPATH")
	if gopath == "" {
		gopath = build.Default.GOPATH
	}
	if list := filepath.SplitList(gopath); len(list) > 0 && list[0] != "" {
		return filepath.Join(list[0], "pkg", "mod")
	}
	return ""
}

// goRoot returns the active Go toolchain root directory, or "" if unavailable.
func goRoot() string {
	if build.Default.GOROOT != "" {
		return build.Default.GOROOT
	}
	return goEnv("GOROOT")
}

// makeTags extracts default GOTAGS build tags from the repository Makefile.
func makeTags(root string) []string {
	data, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(strings.TrimRight(name, "?:+")) != "GOTAGS" {
			continue
		}
		value, _, _ = strings.Cut(value, "#")
		tags := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
		slices.Sort(tags)
		return slices.Compact(tags)
	}
	return nil
}

// platform describes a Go OS/arch pair and its port capabilities.
type platform struct {
	goos, goarch    string
	firstClass, cgo bool
}

// platforms reads supported OS/arch pairs and built-in constraint identifiers from GOROOT,
// ordered with the host platform and first-class ports first.
func platforms(goroot string) ([]platform, map[string]bool, error) {
	file := filepath.Join(goroot, "src", "internal", "platform", "zosarch.go")
	vars, err := mapLiterals(file)
	if err != nil {
		return nil, nil, err
	}
	info := vars["distInfo"]
	if info == nil {
		return nil, nil, fmt.Errorf("%s has no distInfo platform entries", file)
	}
	known := map[string]bool{"unix": true, "gc": true, "gccgo": true}
	var all []platform
	for _, elt := range info.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.CompositeLit)
		if !ok || len(key.Elts) != 2 {
			continue
		}
		goos, okOS := stringLit(key.Elts[0])
		goarch, okArch := stringLit(key.Elts[1])
		if !okOS || !okArch {
			continue
		}
		known[goos], known[goarch] = true, true
		p := platform{goos: goos, goarch: goarch}
		broken := false
		if fields, ok := kv.Value.(*ast.CompositeLit); ok {
			for _, field := range fields.Elts {
				pair, ok := field.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				name, okName := pair.Key.(*ast.Ident)
				value, okValue := pair.Value.(*ast.Ident)
				if !okName || !okValue || value.Name != "true" {
					continue
				}
				switch name.Name {
				case "Broken":
					broken = true
				case "FirstClass":
					p.firstClass = true
				case "CgoSupported":
					p.cgo = true
				}
			}
		}
		if !broken {
			all = append(all, p)
		}
	}
	if names, err := mapLiterals(filepath.Join(goroot, "src", "internal", "syslist", "syslist.go")); err == nil {
		for _, listed := range []string{"KnownOS", "KnownArch"} {
			if lit := names[listed]; lit != nil {
				for _, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if name, ok := stringLit(kv.Key); ok {
							known[name] = true
						}
					}
				}
			}
		}
	}
	if !slices.ContainsFunc(all, func(p platform) bool { return p.goos == runtime.GOOS && p.goarch == runtime.GOARCH }) {
		all = append(all, platform{goos: runtime.GOOS, goarch: runtime.GOARCH})
	}
	rank := func(p platform) int {
		switch {
		case p.goos == runtime.GOOS && p.goarch == runtime.GOARCH:
			return 0
		case p.goarch == runtime.GOARCH && p.firstClass:
			return 1
		case p.goarch == runtime.GOARCH:
			return 2
		case p.firstClass:
			return 3
		}
		return 4
	}
	slices.SortStableFunc(all, func(a, b platform) int { return rank(a) - rank(b) })
	return all, known, nil
}

// mapLiterals parses package-level composite literal variable declarations in file.
func mapLiterals(file string) (map[string]*ast.CompositeLit, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	out := map[string]*ast.CompositeLit{}
	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				if i >= len(value.Values) {
					continue
				}
				if lit, ok := value.Values[i].(*ast.CompositeLit); ok {
					out[name.Name] = lit
				}
			}
		}
	}
	return out, nil
}

// stringLit extracts the unquoted string value from an AST BasicLit.
func stringLit(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	text, err := strconv.Unquote(lit.Value)
	return text, err == nil
}

// target represents a GOOS/GOARCH, cgo, and build tag configuration.
type target struct {
	goos, goarch string
	cgo          bool
	tags         []string
}

func (b target) String() string {
	s := b.goos + "/" + b.goarch
	if b.cgo {
		s += " cgo"
	}
	if len(b.tags) > 0 {
		s += " tags=" + strings.Join(b.tags, ",")
	}
	return s
}

// context builds a go/build.Context for target.
func (b target) context() build.Context {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = b.goos, b.goarch, b.cgo, b.tags
	return ctx
}

// builds reports whether target compiles f based on filename, build tags, and cgo.
func (b target) builds(f *file) bool {
	if f.cgo && !b.cgo {
		return false
	}
	ctx := b.context()
	ctx.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(f.src)), nil }
	match, err := ctx.MatchFile(".", path.Base(f.name))
	return err == nil && match
}

// tagsOf extracts custom build tags from f's build constraints.
func tagsOf(f *file, known map[string]bool) []string {
	seen := map[string]bool{}
	var visit func(constraint.Expr)
	visit = func(e constraint.Expr) {
		switch x := e.(type) {
		case *constraint.TagExpr:
			if !known[x.Tag] && !strings.HasPrefix(x.Tag, "go1.") && !strings.HasPrefix(x.Tag, "goexperiment.") {
				seen[x.Tag] = true
			}
		case *constraint.NotExpr:
			visit(x.X)
		case *constraint.AndExpr:
			visit(x.X)
			visit(x.Y)
		case *constraint.OrExpr:
			visit(x.X)
			visit(x.Y)
		}
	}
	for _, line := range strings.Split(string(f.src[:f.header]), "\n") {
		line = strings.TrimSpace(line)
		if !constraint.IsGoBuild(line) && !constraint.IsPlusBuild(line) {
			continue
		}
		if expr, err := constraint.Parse(line); err == nil {
			visit(expr)
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// subsets returns all index subsets of 0..n-1 ordered by increasing size.
func subsets(n int) [][]int {
	var out [][]int
	total := 1 << n
	for mask := range total {
		var set []int
		for i := range n {
			if mask&(1<<i) != 0 {
				set = append(set, i)
			}
		}
		out = append(out, set)
	}
	slices.SortStableFunc(out, func(a, b []int) int { return len(a) - len(b) })
	return out
}

// findTarget finds the first platform, cgo, and build-tag combination that compiles f.
func findTarget(f *file, base target, all []platform, known map[string]bool) (target, bool) {
	own := tagsOf(f, known)
	cgoNamed := slices.Contains(own, "cgo")
	own = slices.DeleteFunc(own, func(tag string) bool { return tag == "cgo" })
	flips := subsets(len(own))
	for _, p := range all {
		usual := p.goos == base.goos && p.goarch == base.goarch && base.cgo
		settings := []bool{usual}
		if cgoNamed {
			settings = append(settings, !usual)
		}
		for _, cgo := range settings {
			if cgo && !p.cgo {
				continue
			}
			for _, flip := range flips {
				tags := slices.Clone(base.tags)
				for _, i := range flip {
					if at := slices.Index(tags, own[i]); at >= 0 {
						tags = slices.Delete(tags, at, at+1)
					} else {
						tags = append(tags, own[i])
					}
				}
				slices.Sort(tags)
				b := target{goos: p.goos, goarch: p.goarch, cgo: cgo, tags: tags}
				if b.builds(f) {
					return b, true
				}
			}
		}
	}
	return target{}, false
}

// plan assigns each file to a minimal set of build targets and returns any unbuildable files.
func plan(files []*file, base target, all []platform, known map[string]bool) ([]target, []*file) {
	targets := []target{base}
	var none []*file
	for _, f := range files {
		f.target = slices.IndexFunc(targets, func(b target) bool { return b.builds(f) })
		if f.target >= 0 {
			continue
		}
		if b, ok := findTarget(f, base, all, known); ok {
			targets = append(targets, b)
			f.target = len(targets) - 1
			continue
		}
		none = append(none, f)
	}
	return targets, none
}

// node represents a package within a single build configuration.
type node struct {
	// Canonical import path and unique build key (suffixed with package name if shared directory).
	path, key string
	dir       string
	// Relative path from module root for workspace packages.
	rel   string
	tree  bool
	files []*file
	// Source filenames loaded from disk for non-workspace packages.
	names   []string
	imports []string
	// Resolved import targets and cycle-breaking edges.
	resolved map[string]*node
	cut      map[string]bool
	err      error
	// Whether function bodies are type-checked for catalog extraction.
	bodies           bool
	deps, dependents []*node
	pending          atomic.Int32
	pkg              *types.Package
	// Initial parse or type-check errors.
	errs []string
}

// imports implements types.Importer for a node's resolved dependencies.
type imports struct{ n *node }

func (i imports) Import(importPath string) (*types.Package, error) {
	if importPath == "unsafe" {
		return types.Unsafe, nil
	}
	d := i.n.resolved[importPath]
	switch {
	case d == nil:
		return nil, fmt.Errorf("package %s not loaded", importPath)
	case i.n.cut[importPath]:
		return nil, fmt.Errorf("import cycle involving %s", importPath)
	case d.pkg == nil && d.err != nil:
		return nil, d.err
	case d.pkg == nil:
		return nil, fmt.Errorf("package %s has no Go files", importPath)
	}
	return d.pkg, nil
}

// heldUnit defers AST inspection until lang.Language has been type-checked.
type heldUnit struct {
	n    *node
	info *types.Info
}

// world manages parallel type-checking for a single build target.
type world struct {
	t      *Tree
	fset   *token.FileSet
	mod    *goMod
	goroot string
	cache  string
	index  int
	target target
	ctx    build.Context
	byDir  map[string][]*file
	mu     sync.Mutex
	nodes  map[string]*node
	lang   *node
	// Packages imported by pkg/lang that must wait for it before AST walking.
	below map[*node]bool
	held  []heldUnit
	gate  chan struct{}
}

// run discovers dependencies, type-checks packages, and inspects files assigned to this target.
func (w *world) run() {
	var roots []*node
	for _, rel := range slices.Sorted(maps.Keys(w.byDir)) {
		files := w.byDir[rel]
		if !slices.ContainsFunc(files, func(f *file) bool { return f.target == w.index }) {
			continue
		}
		groups := w.groups(files)
		main := importable(groups)
		for _, name := range slices.Sorted(maps.Keys(groups)) {
			group := groups[name]
			if !slices.ContainsFunc(group, func(f *file) bool { return f.target == w.index }) {
				continue
			}
			n := &node{path: w.importPath(rel), dir: filepath.Join(w.t.Root, filepath.FromSlash(rel)), rel: rel, tree: true, files: group,
				imports: importsOf(group), bodies: true}
			n.key = n.path
			if name != main {
				n.key += " " + name
			}
			w.nodes[n.key] = n
			roots = append(roots, n)
		}
	}
	lang, fresh := w.lookup(Library, w.t.Root)
	if fresh {
		roots = append(roots, lang)
	}
	w.lang = lang
	w.discover(roots)
	w.typeAll(w.edges())
	language := languageOf(w.lang.pkg)
	for _, h := range w.held {
		w.read(h.n, h.info, language)
	}
}

// groups buckets buildable files in a directory by package name.
func (w *world) groups(files []*file) map[string][]*file {
	out := map[string][]*file{}
	for _, f := range files {
		if w.target.builds(f) {
			out[f.ast.Name.Name] = append(out[f.ast.Name.Name], f)
		}
	}
	return out
}

// importable returns the single importable package name in groups, or "" if ambiguous.
func importable(groups map[string][]*file) string {
	var names []string
	for name := range groups {
		if name != "main" || len(groups) == 1 {
			names = append(names, name)
		}
	}
	if len(names) == 1 {
		return names[0]
	}
	return ""
}

// importsOf returns sorted unique import paths referenced by files.
func importsOf(files []*file) []string {
	seen := map[string]bool{}
	for _, f := range files {
		for _, spec := range f.ast.Imports {
			if imported, err := strconv.Unquote(spec.Path.Value); err == nil {
				seen[imported] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// importPath returns the Go import path for relative directory rel.
func (w *world) importPath(rel string) string {
	if rel == "." {
		return w.mod.path
	}
	return w.mod.path + "/" + rel
}

// relOf converts a module-local import path to its scanned relative directory.
func (w *world) relOf(importPath string) (string, bool) {
	rel := "."
	if importPath != w.mod.path {
		rest, ok := strings.CutPrefix(importPath, w.mod.path+"/")
		if !ok {
			return "", false
		}
		rel = rest
	}
	_, walked := w.byDir[rel]
	return rel, walked
}

// resolve maps an import path from a package directory to its canonical import path and filesystem directory.
func (w *world) resolve(importPath, from string) (string, string, error) {
	if importPath == w.mod.path || strings.HasPrefix(importPath, w.mod.path+"/") {
		rel := strings.TrimPrefix(strings.TrimPrefix(importPath, w.mod.path), "/")
		return importPath, filepath.Join(w.t.Root, filepath.FromSlash(rel)), nil
	}
	first, _, _ := strings.Cut(importPath, "/")
	if !strings.Contains(first, ".") {
		return importPath, filepath.Join(w.goroot, "src", filepath.FromSlash(importPath)), nil
	}
	src := filepath.Join(w.goroot, "src")
	if rel, err := filepath.Rel(src, from); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "vendor/" + importPath, filepath.Join(src, "vendor", filepath.FromSlash(importPath)), nil
	}
	dir, err := w.mod.dirOf(importPath, w.t.Root, w.cache)
	return importPath, dir, err
}

// lookup returns or creates the package node for importPath.
func (w *world) lookup(importPath, from string) (*node, bool) {
	canonical, dir, err := w.resolve(importPath, from)
	w.mu.Lock()
	defer w.mu.Unlock()
	if n, ok := w.nodes[canonical]; ok {
		return n, false
	}
	n := &node{path: canonical, key: canonical, dir: dir, err: err}
	if err == nil {
		if rel, ok := w.relOf(canonical); ok {
			n.rel, n.tree = rel, true
		}
	}
	w.nodes[canonical] = n
	return n, true
}

// discover concurrently loads package metadata and imports reachable from roots.
func (w *world) discover(roots []*node) {
	var wg sync.WaitGroup
	var visit func(n *node)
	visit = func(n *node) {
		defer wg.Done()
		w.gate <- struct{}{}
		w.fill(n)
		<-w.gate
		n.resolved = map[string]*node{}
		for _, imported := range n.imports {
			if imported == "C" || imported == "unsafe" {
				continue
			}
			found, fresh := w.lookup(imported, n.dir)
			n.resolved[imported] = found
			if fresh {
				wg.Add(1)
				go visit(found)
			}
		}
	}
	for _, n := range roots {
		wg.Add(1)
		go visit(n)
	}
	wg.Wait()
}

// fill populates source files and import paths for node n.
func (w *world) fill(n *node) {
	switch {
	case n.err != nil, n.tree && n.files != nil:
	case n.tree:
		groups := w.groups(w.byDir[n.rel])
		name := importable(groups)
		if name == "" {
			n.err = fmt.Errorf("%s has no unique buildable package for %s", n.rel, w.target)
			return
		}
		n.files, n.imports = groups[name], importsOf(groups[name])
	default:
		p, err := w.ctx.ImportDir(n.dir, 0)
		if err != nil {
			n.err = err
			return
		}
		n.names = append(slices.Clone(p.GoFiles), p.CgoFiles...)
		n.imports = p.Imports
	}
}

// edges builds the dependency DAG, breaking import cycles and ordering pkg/lang before dependent packages.
func (w *world) edges() []*node {
	nodes := slices.Collect(maps.Values(w.nodes))
	for _, n := range nodes {
		seen := map[*node]bool{n: true}
		for _, imported := range n.imports {
			d := n.resolved[imported]
			if d == n {
				if n.cut == nil {
					n.cut = map[string]bool{}
				}
				n.cut[imported] = true
			}
			if d == nil || seen[d] {
				continue
			}
			seen[d] = true
			n.deps = append(n.deps, d)
		}
	}
	cutCycles(nodes)
	w.below = map[*node]bool{}
	var mark func(n *node)
	mark = func(n *node) {
		for _, d := range n.deps {
			if !w.below[d] {
				w.below[d] = true
				mark(d)
			}
		}
	}
	mark(w.lang)
	for _, n := range nodes {
		if n.bodies && n != w.lang && !w.below[n] && !slices.Contains(n.deps, w.lang) {
			n.deps = append(n.deps, w.lang)
		}
	}
	for _, n := range nodes {
		n.pending.Store(int32(len(n.deps)))
		for _, d := range n.deps {
			d.dependents = append(d.dependents, n)
		}
	}
	return nodes
}

// cutCycles uses Tarjan's SCC algorithm to break import cycles before topological type-checking.
func cutCycles(nodes []*node) {
	index := map[*node]int{}
	low := map[*node]int{}
	stacked := map[*node]bool{}
	var stack []*node
	var connect func(n *node)
	connect = func(n *node) {
		index[n], low[n] = len(index), len(index)
		stack = append(stack, n)
		stacked[n] = true
		for _, d := range n.deps {
			if _, seen := index[d]; !seen {
				connect(d)
				low[n] = min(low[n], low[d])
			} else if stacked[d] {
				low[n] = min(low[n], index[d])
			}
		}
		if low[n] != index[n] {
			return
		}
		ring := map[*node]bool{}
		for {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			stacked[top] = false
			ring[top] = true
			if top == n {
				break
			}
		}
		if len(ring) == 1 {
			return
		}
		for member := range ring {
			member.deps = slices.DeleteFunc(member.deps, func(d *node) bool { return ring[d] })
			for imported, d := range member.resolved {
				if ring[d] {
					if member.cut == nil {
						member.cut = map[string]bool{}
					}
					member.cut[imported] = true
				}
			}
		}
	}
	for _, n := range nodes {
		if _, seen := index[n]; !seen {
			connect(n)
		}
	}
}

// typeAll type-checks packages in topological dependency order across GOMAXPROCS workers.
func (w *world) typeAll(nodes []*node) {
	if len(nodes) == 0 {
		return
	}
	ready := make(chan *node, len(nodes))
	for _, n := range nodes {
		if n.pending.Load() == 0 {
			ready <- n
		}
	}
	var left atomic.Int64
	left.Store(int64(len(nodes)))
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range ready {
				w.typeOne(n)
				for _, up := range n.dependents {
					if up.pending.Add(-1) == 0 {
						ready <- up
					}
				}
				if left.Add(-1) == 0 {
					close(ready)
				}
			}
		}()
	}
	wg.Wait()
}

// typeOne type-checks a single package, recovering from go/types panics so dependents can still proceed.
func (w *world) typeOne(n *node) {
	defer func() {
		if p := recover(); p != nil {
			n.errs = append(n.errs, fmt.Sprintf("type checker panic: %v", p))
		}
	}()
	var files []*ast.File
	switch {
	case n.err != nil:
	case n.tree:
		for _, f := range n.files {
			files = append(files, f.ast)
		}
	default:
		for _, name := range n.names {
			parsed, err := parser.ParseFile(w.fset, filepath.Join(n.dir, name), nil, parser.SkipObjectResolution)
			if err != nil && len(n.errs) < 3 {
				n.errs = append(n.errs, w.said(err))
			}
			if parsed != nil {
				files = append(files, parsed)
			}
		}
	}
	if len(files) == 0 {
		return
	}
	conf := types.Config{
		Importer:                 imports{n},
		IgnoreFuncBodies:         !n.bodies,
		FakeImportC:              true,
		DisableUnusedImportCheck: true,
		Sizes:                    types.SizesFor("gc", w.target.goarch),
		Error: func(err error) {
			if soft, ok := err.(types.Error); ok && soft.Soft {
				return
			}
			if len(n.errs) < 3 {
				n.errs = append(n.errs, w.said(err))
			}
		},
	}
	if n.tree && version.IsValid("go"+w.mod.goVersion) {
		conf.GoVersion = version.Lang("go" + w.mod.goVersion)
	}
	var info *types.Info
	if n.bodies {
		info = &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
	}
	n.pkg, _ = conf.Check(n.path, w.fset, files, info)
	if !n.bodies {
		return
	}
	if w.below[n] {
		w.mu.Lock()
		w.held = append(w.held, heldUnit{n: n, info: info})
		w.mu.Unlock()
		return
	}
	language := languageOf(n.pkg)
	if n != w.lang {
		language = languageOf(w.lang.pkg)
	}
	w.read(n, info, language)
}

// said formats an error with paths relative to the module root.
func (w *world) said(err error) string {
	text := err.Error()
	if rel, ok := strings.CutPrefix(text, w.t.Root+string(filepath.Separator)); ok {
		return rel
	}
	return text
}

// languageOf returns *lang.Language from the type-checked pkg/lang package, or nil.
func languageOf(pkg *types.Package) types.Type {
	if pkg == nil {
		return nil
	}
	if name, ok := pkg.Scope().Lookup("Language").(*types.TypeName); ok {
		return types.NewPointer(name.Type())
	}
	return nil
}

// read runs AST extraction on files assigned to this build target.
func (w *world) read(n *node, info *types.Info, language types.Type) {
	why := fmt.Sprintf("receiver type unknown under %s", w.target)
	if len(n.errs) > 0 {
		why = fmt.Sprintf("type error under %s: %s", w.target, n.errs[0])
	}
	for _, f := range n.files {
		if f.target != w.index {
			continue
		}
		d, known := w.t.domainOf(f.dir)
		r := &reading{t: w.t, fset: w.fset, f: f, info: info, language: language, why: why, domain: d, known: known,
			forwards: w.t.library(n.path), dotted: w.t.dotted(f)}
		r.walk()
		w.t.add(r)
	}
}
