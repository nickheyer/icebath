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

// The go.mod facts the guard reads: the module path, its Go version, the version for each required module, and module replacements
type goMod struct {
	path, goVersion string
	require         map[string]string
	replace         map[string]replacement
}

// A replacement for a module, or for one version: a folder when version is empty, otherwise a module at a version
type replacement struct {
	path, version string
}

// Reads the go.mod file in the module root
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
		return nil, errors.New("go.mod lacks a module line")
	}
	return m, nil
}

// One go.mod line: its verb and the words after it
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

// Finds the folder for a package in a required module, trying modules with longer paths first
func (m *goMod) dirOf(importPath, root, cache string) (string, error) {
	var modules []string
	for module := range m.require {
		if importPath == module || strings.HasPrefix(importPath, module+"/") {
			modules = append(modules, module)
		}
	}
	if len(modules) == 0 {
		return "", fmt.Errorf("go.mod requires nothing that provides %s", importPath)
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
	return "", fmt.Errorf("%s is in no module go.mod requires: %s", importPath, strings.Join(tried, ", "))
}

// Finds the folder for a required module: its replacement folder, or the module cache's copy for the module or for its replacement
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
		return "", errors.New("the module cache can't be found")
	}
	return filepath.Join(cache, filepath.FromSlash(escaped(module)+"@"+escaped(v))), nil
}

// Escapes a module path or version for a folder in the module cache, with each capital letter written as an exclamation mark and the
// small letter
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

// Returns a go command setting from the environment, otherwise from the file go env -w writes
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

// Returns the module cache folder for downloaded modules, empty when it can't be found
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

// Returns the root folder for the Go installation the tests run with, empty when it can't be found
func goRoot() string {
	if build.Default.GOROOT != "" {
		return build.Default.GOROOT
	}
	return goEnv("GOROOT")
}

// Build tags the Makefile builds and tests with when given none, sorted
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

// A platform Go builds for, whether it is a first-class port, and whether cgo works on it
type platform struct {
	goos, goarch    string
	firstClass, cgo bool
}

// Lists the platforms the toolchain builds for, from its internal/platform list without the broken ports, in this order: the computer's
// own platform, first-class ports with its architecture, other ports with its architecture, other first-class ports, and the rest. It also
// gives every word a build constraint can use besides build tags: each system and architecture the toolchain knows, unix and the compilers
func platforms(goroot string) ([]platform, map[string]bool, error) {
	file := filepath.Join(goroot, "src", "internal", "platform", "zosarch.go")
	vars, err := mapLiterals(file)
	if err != nil {
		return nil, nil, err
	}
	info := vars["distInfo"]
	if info == nil {
		return nil, nil, fmt.Errorf("%s has an empty platform list", file)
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

// Composite literals a Go file assigns to package variables, by variable name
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

// The text in a string literal
func stringLit(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	text, err := strconv.Unquote(lit.Value)
	return text, err == nil
}

// A build the tree is typed in: a platform, whether cgo is on, and the sorted build tags
type target struct {
	goos, goarch string
	cgo          bool
	tags         []string
}

func (b target) String() string {
	s := b.goos + "/" + b.goarch
	if b.cgo {
		s += " with cgo"
	}
	if len(b.tags) > 0 {
		s += " with the tags " + strings.Join(b.tags, ",")
	}
	return s
}

// The build context for the build, reading files from the disk
func (b target) context() build.Context {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = b.goos, b.goarch, b.cgo, b.tags
	return ctx
}

// Whether the build builds a tree file: its name and build constraints match, and it uses cgo only with cgo on
func (b target) builds(f *file) bool {
	if f.cgo && !b.cgo {
		return false
	}
	ctx := b.context()
	ctx.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(f.src)), nil }
	match, err := ctx.MatchFile(".", path.Base(f.name))
	return err == nil && match
}

// Build tags in a file's build constraints, leaving out systems, architectures, compilers, Go versions and experiments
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

// Every set of n indexes, smaller sets first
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

// Finds the first build that builds a file, trying the platforms in order. Cgo stays on where the base build has it on its own platform
// and off on every other platform, which matches the go command for a build for another platform. Where the file names cgo and cgo works,
// the other cgo setting is tried next. The base build's tags are tried first unchanged, then with one of the file's own tags switched,
// then with two, and so on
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

// plan returns the builds that together cover every file in the tree, the base build first, with each file assigned to the first build
// that builds it. It also returns the files outside every build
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

// A package typed in one build: a tree package from the files read already, or a toolchain or module package from its folder
type node struct {
	// Import path the package is typed under, and its key in the build: the path, followed by the package name for a second package in
	// a tree folder
	path, key string
	dir       string
	// The package folder below the root, for a tree package
	rel   string
	tree  bool
	files []*file
	// Names for the files read from the package folder
	names   []string
	imports []string
	// The package for each import path, and the imports that would close a cycle
	resolved map[string]*node
	cut      map[string]bool
	err      error
	// Typed with function bodies, and the files this build is the first to build read for the catalogs
	bodies           bool
	deps, dependents []*node
	pending          atomic.Int32
	pkg              *types.Package
	// First errors from reading and typing the package
	errs []string
}

// A package's imports, resolved for its build
type imports struct{ n *node }

func (i imports) Import(importPath string) (*types.Package, error) {
	if importPath == "unsafe" {
		return types.Unsafe, nil
	}
	d := i.n.resolved[importPath]
	switch {
	case d == nil:
		return nil, fmt.Errorf("%s was not read", importPath)
	case i.n.cut[importPath]:
		return nil, fmt.Errorf("importing %s closes an import cycle", importPath)
	case d.pkg == nil && d.err != nil:
		return nil, d.err
	case d.pkg == nil:
		return nil, fmt.Errorf("%s has no Go files to type", importPath)
	}
	return d.pkg, nil
}

// A package with files to read, typed before the language library and read once every package is typed
type heldUnit struct {
	n    *node
	info *types.Info
}

// One build for the tree: the packages with files it is the first to build, typed with everything they import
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
	// Packages the language library imports, typed before it
	below map[*node]bool
	held  []heldUnit
	gate  chan struct{}
}

// Reads the files this build is the first to build, after typing its packages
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

// The files in a tree folder that the build builds, by package name
func (w *world) groups(files []*file) map[string][]*file {
	out := map[string][]*file{}
	for _, f := range files {
		if w.target.builds(f) {
			out[f.ast.Name.Name] = append(out[f.ast.Name.Name], f)
		}
	}
	return out
}

// Returns the package name other packages import from a folder: its only package, or its only package besides main. Empty when there is
// no such package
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

// Every import path the files name, once each and sorted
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

// The import path for a module folder
func (w *world) importPath(rel string) string {
	if rel == "." {
		return w.mod.path
	}
	return w.mod.path + "/" + rel
}

// Returns the module folder for an import path, and whether the tree read it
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

// Returns the import path the build types an import under and the package folder: in the module, in the toolchain, or in a module go.mod
// requires. An import made by a toolchain package resolves to the toolchain's own vendored copy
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

// Returns the package for an import, made the first time it is named, and whether it was made now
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

// Reads every package the roots import, and their imports in turn, many at once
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

// Reads the files and imports for a package: a tree folder from the files the build builds, any other package from its folder
func (w *world) fill(n *node) {
	switch {
	case n.err != nil, n.tree && n.files != nil:
	case n.tree:
		groups := w.groups(w.byDir[n.rel])
		name := importable(groups)
		if name == "" {
			n.err = fmt.Errorf("%s has no single package %s builds", n.rel, w.target)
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

// Links each package to the packages typed before it: its imports, except an import that closes a cycle, and the language library for
// every package with files to read, except packages the library imports itself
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

// Drops every import between packages that import each other in a ring from the packages typed first, and marks each such import so
// typing the package reports a cycle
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

// Types every package once the packages before it are typed, as many at once as there are processors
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

// Types one package, with function bodies for a package with files to read, and reads those files. A panic in the type checker becomes
// the package's error, so the packages after it are still typed and get the reason
func (w *world) typeOne(n *node) {
	defer func() {
		if p := recover(); p != nil {
			n.errs = append(n.errs, fmt.Sprintf("the type checker panicked: %v", p))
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

// Words an error from reading or typing, naming a module file by its path below the root
func (w *world) said(err error) string {
	text := err.Error()
	if rel, ok := strings.CutPrefix(text, w.t.Root+string(filepath.Separator)); ok {
		return rel
	}
	return text
}

// The type *lang.Language in a build of the language library, nil when the library did not type
func languageOf(pkg *types.Package) types.Type {
	if pkg == nil {
		return nil
	}
	if name, ok := pkg.Scope().Lookup("Language").(*types.TypeName); ok {
		return types.NewPointer(name.Type())
	}
	return nil
}

// Reads the package files this build is the first to build: their messages, their registry copy, and the texts left outside a message
func (w *world) read(n *node, info *types.Info, language types.Type) {
	why := fmt.Sprintf("in %s nothing types the receiver", w.target)
	if len(n.errs) > 0 {
		why = fmt.Sprintf("in %s the package does not type: %s", w.target, n.errs[0])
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
