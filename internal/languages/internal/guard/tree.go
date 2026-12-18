// Package guard statically analyzes the Go source tree to verify localized strings and
// bundled translation catalogs against domain mappings.
package guard

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

const (
	// Module path
	Module = "github.com/nickheyer/icebath/v2"
	// Library is the core localization package defining Language and message functions.
	Library = Module + "/pkg/lang"
	// Host is the relative path to the core host's bundled catalog directory.
	Host = "internal/languages/locales"
	// Bundled catalog directory and domain manifest file names.
	catalogsName = "locales"
	domainsName  = "domains.yaml"
)

// Domain maps a source directory to a catalog domain file; Whole enforces strict user-facing string checks.
type Domain struct {
	Folder string
	Domain string `yaml:"domain"`
	Whole  bool   `yaml:"whole"`
	// Catalogs is the relative path to the catalog root directory.
	Catalogs string `yaml:"-"`
}

// Speaker represents a catalog root and its domain mappings, ordered longest prefix first.
type Speaker struct {
	Catalogs string
	Domains  []Domain
}

// ReadSpeaker loads and parses domains.yaml from a catalog directory.
func ReadSpeaker(root, catalogs string) (Speaker, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(catalogs), domainsName))
	if err != nil {
		return Speaker{}, err
	}
	var listed map[string]Domain
	if err := yaml.Unmarshal(data, &listed); err != nil {
		return Speaker{}, err
	}
	s := Speaker{Catalogs: catalogs}
	for folder, d := range listed {
		d.Folder, d.Catalogs = folder, catalogs
		s.Domains = append(s.Domains, d)
	}
	slices.SortFunc(s.Domains, longestFirst)
	return s, nil
}

// longestFirst sorts domains by descending path length, breaking ties lexicographically.
func longestFirst(a, b Domain) int {
	return cmp.Or(len(b.Folder)-len(a.Folder), strings.Compare(a.Folder, b.Folder))
}

// Speakers discovers all catalog roots containing a domains.yaml file in the module.
func Speakers(root string) ([]Speaker, error) {
	var out []Speaker
	err := filepath.WalkDir(root, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() || at == root {
			return nil
		}
		rel, err := filepath.Rel(root, at)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if skipped(root, at, rel, entry.Name(), "") {
			return filepath.SkipDir
		}
		if entry.Name() != catalogsName {
			return nil
		}
		if _, err := os.Stat(filepath.Join(at, domainsName)); err != nil {
			return nil
		}
		s, err := ReadSpeaker(root, rel)
		if err != nil {
			return fmt.Errorf("%s/%s: %w", rel, domainsName, err)
		}
		out = append(out, s)
		return filepath.SkipDir
	})
	slices.SortFunc(out, func(a, b Speaker) int { return strings.Compare(a.Catalogs, b.Catalogs) })
	return out, err
}

// Folders returns the sorted list of source directories configured for the speaker.
func (s Speaker) Folders() []string {
	var folders []string
	for _, d := range s.Domains {
		folders = append(folders, d.Folder)
	}
	slices.Sort(folders)
	return folders
}

// Facts configures how guard identifies localized calls, registry fields, and domains.
type Facts struct {
	// Libraries lists additional localization wrapper packages whose T, N, As, and Errorf calls count as localized.
	Libraries []string
	// Copy maps fully-qualified struct type names to registry field names holding translatable strings.
	Copy map[string][]string
	// Domains maps source directories to catalog domains.
	Domains []Domain
}

// HostCopy returns the translatable struct fields used across core host registries.
func HostCopy() map[string][]string {
	return map[string][]string{
		Module + "/internal/config.Section":   {"Title", "About"},
		Module + "/internal/config.Setting":   {"Title", "About", "Help", "Counts"},
		Module + "/internal/config.Option":    {"Title", "About"},
		Module + "/internal/config.Entry":     {"Noun", "Name"},
		Module + "/internal/config.GroupInfo": {"Title"},
		Module + "/internal/slash.Command":    {"Help"},
		Module + "/internal/tools.Def":        {"Title", "About"},
		Module + "/internal/doctor.Check":     {"Title"},
		Module + "/internal/doctor.AreaInfo":  {"Title"},
		Module + "/internal/security.Check":   {"Title"},
		Module + "/internal/status.Section":   {"Title"},
		Module + "/internal/runner.Service":   {"Title", "About"},
		Module + "/internal/backup.Kept":      {"Title"},
		"github.com/spf13/cobra.Command":      {"Short", "Long"},
	}
}

// Said represents a localized string literal or registry field extracted from Go source.
type Said struct {
	Key, At      string
	Domain       Domain
	Copy, Marked bool
}

// Finding describes a guard check violation at a specific source location.
type Finding struct {
	File string
	Line int
	Why  string
}

// At returns the finding location formatted as file:line.
func (f Finding) At() string { return f.File + ":" + strconv.Itoa(f.Line) }

func (f Finding) String() string { return f.At() + ": " + f.Why }

// Tree contains extracted localized strings and violations across all build configurations.
type Tree struct {
	Root                    string
	Texts                   []Said
	Loose, Untyped, Outside []Finding
	// Unread lists source files that failed to parse.
	Unread []string
	facts  Facts
	mu     sync.Mutex
}

// Root locates the module root directory containing go.mod.
func Root() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", os.ErrNotExist
		}
		dir = parent
	}
}

// Skip returns a skip reason if the source tree failed to load or has parse errors.
func Skip(t *Tree, err error) string {
	switch {
	case err != nil:
		return "failed to read source tree (reported by parse check): " + err.Error()
	case len(t.Unread) > 0:
		return fmt.Sprintf("%d Go files failed to parse (reported by parse check)", len(t.Unread))
	}
	return ""
}

// Read parses and type-checks Go packages under folder across matching platform/tag builds,
// extracting localized strings and guard findings.
func Read(root, folder string, facts Facts, skip, only []string) (*Tree, error) {
	mod, err := readGoMod(root)
	if err != nil {
		return nil, err
	}
	goroot := goRoot()
	if goroot == "" {
		return nil, errors.New("missing Go installation (GOROOT)")
	}
	all, known, err := platforms(goroot)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	files, unread, err := parseTree(fset, root, folder)
	if err != nil {
		return nil, err
	}
	facts.Domains = slices.Clone(facts.Domains)
	slices.SortFunc(facts.Domains, longestFirst)
	t := &Tree{Root: root, Unread: unread, facts: facts}
	files = t.chosen(files, skip, only)
	base := target{goos: runtime.GOOS, goarch: runtime.GOARCH, cgo: build.Default.CgoEnabled, tags: makeTags(root)}
	targets, none := plan(files, base, all, known)
	for _, f := range none {
		t.unbuilt(fset, f)
	}
	byDir := map[string][]*file{}
	for _, f := range files {
		byDir[f.dir] = append(byDir[f.dir], f)
	}
	cache := moduleCache()
	for i, b := range targets {
		w := &world{t: t, fset: fset, mod: mod, goroot: goroot, cache: cache, index: i, target: b, ctx: b.context(), byDir: byDir,
			nodes: map[string]*node{}, gate: make(chan struct{}, 4*runtime.GOMAXPROCS(0))}
		w.run()
	}
	t.sort()
	return t, nil
}

// under reports whether dir is equal to or nested under any path in folders.
func under(dir string, folders []string) bool {
	return slices.ContainsFunc(folders, func(folder string) bool { return dir == folder || strings.HasPrefix(dir, folder+"/") })
}

// chosen filters source files by skip and only directory lists.
func (t *Tree) chosen(files []*file, skip, only []string) []*file {
	importing := map[string]bool{}
	for _, f := range files {
		for _, spec := range f.ast.Imports {
			if imported, err := strconv.Unquote(spec.Path.Value); err == nil && slices.Contains(t.facts.Libraries, imported) {
				importing[f.dir] = true
			}
		}
	}
	return slices.DeleteFunc(files, func(f *file) bool {
		return under(f.dir, skip) || only != nil && !under(f.dir, only) && !importing[f.dir]
	})
}

// domainOf returns the matching domain for dir, or false if none applies.
func (t *Tree) domainOf(dir string) (Domain, bool) {
	for _, d := range t.facts.Domains {
		if dir == d.Folder || strings.HasPrefix(dir, d.Folder+"/") {
			return d, true
		}
	}
	return Domain{}, false
}

// library reports whether importPath is a configured localization package.
func (t *Tree) library(importPath string) bool {
	return importPath == Library || slices.Contains(t.facts.Libraries, importPath)
}

// file stores a parsed Go source file and its assigned build target index.
type file struct {
	name, dir string
	src       []byte
	ast       *ast.File
	header    int
	cgo       bool
	target    int
}

// skipped reports whether a directory should be excluded from scanning (hidden, testdata, vendor, nested modules, dev, or pkg/gen).
func skipped(root, at, rel, name, folder string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" ||
		folder == "" && (rel == "dev" || rel == "pkg/gen") {
		return true
	}
	_, err := os.Stat(filepath.Join(at, "go.mod"))
	return err == nil && at != root
}

// parseTree concurrently parses all non-test Go files under folder and collects any parse errors.
func parseTree(fset *token.FileSet, root, folder string) ([]*file, []string, error) {
	start := filepath.Join(root, filepath.FromSlash(folder))
	var (
		mu     sync.Mutex
		files  []*file
		unread []string
		wg     sync.WaitGroup
	)
	gate := make(chan struct{}, runtime.GOMAXPROCS(0))
	err := filepath.WalkDir(start, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, at)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		name := entry.Name()
		if entry.IsDir() {
			if at == start {
				return nil
			}
			if skipped(root, at, rel, name, folder) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, ".") ||
			strings.HasPrefix(name, "_") {
			return nil
		}
		wg.Add(1)
		gate <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-gate }()
			src, err := os.ReadFile(at)
			var parsed *ast.File
			if err == nil {
				parsed, err = parser.ParseFile(fset, at, src, parser.SkipObjectResolution)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				unread = append(unread, err.Error())
				return
			}
			f := &file{name: rel, dir: path.Dir(rel), src: src, ast: parsed, target: -1}
			f.header = fset.File(parsed.Package).Offset(parsed.Package)
			for _, spec := range parsed.Imports {
				if spec.Path.Value == `"C"` {
					f.cgo = true
				}
			}
			files = append(files, f)
		}()
		return nil
	})
	wg.Wait()
	slices.SortFunc(files, func(a, b *file) int { return strings.Compare(a.name, b.name) })
	slices.Sort(unread)
	return files, unread, err
}

// add merges a single file's extracted strings and findings into the tree.
func (t *Tree) add(r *reading) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Texts = append(t.Texts, r.texts...)
	t.Loose = append(t.Loose, r.loose...)
	t.Untyped = append(t.Untyped, r.untyped...)
	t.Outside = append(t.Outside, r.outside...)
}

// sort orders extracted strings and findings deterministically by file and line.
func (t *Tree) sort() {
	byPlace := func(a, b Finding) int {
		return cmp.Or(strings.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), strings.Compare(a.Why, b.Why))
	}
	for _, list := range []*[]Finding{&t.Loose, &t.Untyped, &t.Outside} {
		slices.SortFunc(*list, byPlace)
	}
	slices.SortFunc(t.Texts, func(a, b Said) int { return cmp.Or(strings.Compare(a.At, b.At), strings.Compare(a.Key, b.Key)) })
}

// unbuilt records potential localization calls in files skipped by every build configuration.
func (t *Tree) unbuilt(fset *token.FileSet, f *file) {
	names := map[string]string{}
	for _, spec := range f.ast.Imports {
		imported, _ := strconv.Unquote(spec.Path.Value)
		name := path.Base(imported)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = imported
	}
	inLibrary := t.library(Module + "/" + f.dir)
	ast.Inspect(f.ast, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch fun := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			if !inLibrary && !t.dotted(f) {
				return true
			}
			name = fun.Name
		case *ast.SelectorExpr:
			name = fun.Sel.Name
			if x, ok := ast.Unparen(fun.X).(*ast.Ident); ok {
				if imported, ok := names[x.Name]; ok {
					if !t.library(imported) {
						return true
					}
					break
				}
			}
			if name == "Errorf" {
				return true
			}
		default:
			return true
		}
		if messageNames()[name] {
			t.Untyped = append(t.Untyped, Finding{File: f.name, Line: fset.Position(call.Lparen).Line,
				Why: types.ExprString(call.Fun) + " may be a localization call, but no build configuration compiles this file"})
		}
		return true
	})
}

// dotted reports whether f dot-imports any configured localization library.
func (t *Tree) dotted(f *file) bool {
	for _, spec := range f.ast.Imports {
		imported, _ := strconv.Unquote(spec.Path.Value)
		if spec.Name != nil && spec.Name.Name == "." && t.library(imported) {
			return true
		}
	}
	return false
}

// Recognized localization function and method names.
var (
	messageNames = sync.OnceValue(func() map[string]bool { return map[string]bool{"T": true, "N": true, "As": true, "Errorf": true} })
	methodNames  = sync.OnceValue(func() map[string]bool { return map[string]bool{"T": true, "N": true, "As": true} })
)

// verdict classifies whether a call expression targets a localization function or method.
type verdict int

const (
	// Not a localization function or method.
	noMessage verdict = iota
	// Confirmed localization function or *lang.Language method.
	aMessage
	// Matching name on an untyped receiver.
	mayBeMessage
)

// reading accumulates localization findings for a single type-checked Go file.
type reading struct {
	t    *Tree
	fset *token.FileSet
	f    *file
	info *types.Info
	// Pointer type *lang.Language for this build, or nil if unavailable.
	language types.Type
	// Context message explaining why an expression lacked type information.
	why    string
	domain Domain
	known  bool
	// Whether this package forwards localization calls or dot-imports a localization library.
	forwards, dotted        bool
	texts                   []Said
	loose, untyped, outside []Finding
}

// place constructs a Finding at pos in the current file.
func (r *reading) place(pos token.Pos, why string) Finding {
	return Finding{File: r.f.name, Line: r.fset.Position(pos).Line, Why: why}
}

// walk inspects the AST of r.f for localization calls, function values, registry copy, and unwrapped strings.
func (r *reading) walk() {
	called := map[ast.Expr]bool{}
	ast.Inspect(r.f.ast, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok {
			called[ast.Unparen(call.Fun)] = true
		}
		return true
	})
	whole := r.known && r.domain.Whole
	var visit func(ast.Node) bool
	visit = func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CallExpr:
			r.call(n)
			if whole {
				r.leftOutside(n)
			}
		case *ast.SelectorExpr:
			if !called[n] {
				r.handedOn(n)
			}
			ast.Inspect(n.X, visit)
			return false
		case *ast.Ident:
			if !called[n] {
				r.handedOn(n)
			}
		case *ast.CompositeLit:
			if whole {
				r.registry(n)
			}
		case *ast.ReturnStmt:
			if whole && strings.HasSuffix(r.f.dir, "/slash") {
				for _, result := range n.Results {
					if text, _ := r.text(result); sentence(text) {
						r.outside = append(r.outside, r.place(result.Pos(), "slash command returns unwrapped user-facing string "+strconv.Quote(text)))
					}
				}
			}
		}
		return true
	}
	ast.Inspect(r.f.ast, visit)
}

// callee classifies fun and returns its method name and receiver argument offset (1 for method expressions).
func (r *reading) callee(fun ast.Expr) (verdict, string, int) {
	switch e := ast.Unparen(fun).(type) {
	case *ast.Ident:
		if obj := r.info.Uses[e]; obj != nil {
			return r.object(obj)
		}
		if messageNames()[e.Name] && (r.dotted || r.forwards) {
			return mayBeMessage, e.Name, 0
		}
	case *ast.SelectorExpr:
		if sel := r.info.Selections[e]; sel != nil {
			return r.selected(sel)
		}
		if obj := r.info.Uses[e.Sel]; obj != nil {
			return r.object(obj)
		}
		if x, ok := ast.Unparen(e.X).(*ast.Ident); ok {
			if name, ok := r.info.Uses[x].(*types.PkgName); ok {
				if r.t.library(name.Imported().Path()) && messageNames()[e.Sel.Name] {
					return mayBeMessage, e.Sel.Name, 0
				}
				return noMessage, "", 0
			}
		}
		if !methodNames()[e.Sel.Name] {
			return noMessage, "", 0
		}
		// A validly typed receiver without a selection cannot be *lang.Language.
		if typed, ok := r.info.Types[e.X]; ok && typed.Type != nil && !invalid(typed.Type) {
			return noMessage, "", 0
		}
		return mayBeMessage, e.Sel.Name, 0
	}
	return noMessage, "", 0
}

// invalid reports whether t is the invalid placeholder type from a type-check error.
func invalid(t types.Type) bool {
	basic, ok := t.(*types.Basic)
	return ok && basic.Kind() == types.Invalid
}

// object classifies a resolved *types.Func symbol.
func (r *reading) object(obj types.Object) (verdict, string, int) {
	fn, ok := obj.(*types.Func)
	if !ok || !messageNames()[fn.Name()] {
		return noMessage, "", 0
	}
	signature, ok := fn.Type().(*types.Signature)
	if !ok {
		return noMessage, "", 0
	}
	if recv := signature.Recv(); recv != nil {
		if methodNames()[fn.Name()] && isLanguage(recv.Type()) {
			return aMessage, fn.Name(), 0
		}
		return noMessage, "", 0
	}
	if fn.Pkg() != nil && r.t.library(fn.Pkg().Path()) {
		return aMessage, fn.Name(), 0
	}
	return noMessage, "", 0
}

// selected classifies a method selection on a *lang.Language, interface, or constrained type parameter.
func (r *reading) selected(sel *types.Selection) (verdict, string, int) {
	fn, ok := sel.Obj().(*types.Func)
	if !ok || !methodNames()[fn.Name()] {
		return noMessage, "", 0
	}
	skip := 0
	if sel.Kind() == types.MethodExpr {
		skip = 1
	}
	if signature, ok := fn.Type().(*types.Signature); ok && signature.Recv() != nil && isLanguage(signature.Recv().Type()) {
		return aMessage, fn.Name(), skip
	}
	if r.satisfied(sel.Recv()) {
		return aMessage, fn.Name(), skip
	}
	return noMessage, "", 0
}

// satisfied reports whether *lang.Language implements or satisfies t.
func (r *reading) satisfied(t types.Type) bool {
	if r.language == nil {
		return false
	}
	t = types.Unalias(t)
	if param, ok := t.(*types.TypeParam); ok {
		constraint, ok := param.Constraint().Underlying().(*types.Interface)
		return ok && types.Satisfies(r.language, constraint)
	}
	iface, ok := t.Underlying().(*types.Interface)
	return ok && types.Implements(r.language, iface)
}

// isLanguage reports whether t is lang.Language or *lang.Language.
func isLanguage(t types.Type) bool {
	t = types.Unalias(t)
	if pointer, ok := t.(*types.Pointer); ok {
		t = types.Unalias(pointer.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == Library && obj.Name() == "Language"
}

// call validates a localization call expression and extracts its catalog key.
func (r *reading) call(call *ast.CallExpr) {
	v, name, skip := r.callee(call.Fun)
	switch v {
	case mayBeMessage:
		r.untyped = append(r.untyped, r.place(call.Lparen, fmt.Sprintf("%s may be a localization call, but %s",
			types.ExprString(call.Fun), r.why)))
		return
	case noMessage:
		return
	}
	text := func(i int) (string, bool) {
		if i += skip; i >= len(call.Args) {
			return "", false
		}
		value, holed := r.text(call.Args[i])
		if holed {
			if !r.forwards {
				r.loose = append(r.loose, r.place(call.Lparen, "localized English string is not constant: "+strconv.Quote(value)))
			}
			return "", false
		}
		return value, true
	}
	var key string
	var marked bool
	// Format strings in the call and the starting index of format arguments.
	var formats []string
	first := 0
	switch name {
	case "T", "Errorf":
		english, ok := text(0)
		if !ok {
			return
		}
		key, marked = lang.Key(english, "", "", false, false), lang.Marked(english)
		formats, first = []string{english}, 1
	case "N":
		one, okOne := text(1)
		many, okMany := text(2)
		if !okOne || !okMany {
			return
		}
		key, marked = lang.Key(many, one, "", true, false), lang.Marked(one) || lang.Marked(many)
		formats, first = []string{one, many}, 3
	case "As":
		context, okContext := text(0)
		english, ok := text(1)
		if !okContext || !ok {
			return
		}
		key, marked = lang.Key(english, "", context, false, false), lang.Marked(english) || lang.Marked(context)
		formats, first = []string{english}, 2
	default:
		return
	}
	// Skip argument count validation for variadic forwarding calls.
	if given := len(call.Args) - skip - first; !call.Ellipsis.IsValid() && !r.forwards {
		for _, format := range formats {
			if takes := lang.Takes(format); takes > given {
				r.loose = append(r.loose, r.place(call.Lparen, fmt.Sprintf("message %s expects %d format arguments, got %d",
					strconv.Quote(format), takes, max(given, 0))))
				break
			}
		}
	}
	at := r.place(call.Lparen, "")
	if !r.known {
		at.Why = r.f.dir + " uses localization calls without a domain entry in domains.yaml"
		r.loose = append(r.loose, at)
		return
	}
	r.texts = append(r.texts, Said{Key: key, At: at.At(), Domain: r.domain, Marked: marked})
}

// handedOn flags localization functions or methods passed as values instead of called directly.
func (r *reading) handedOn(expr ast.Expr) {
	if r.forwards {
		return
	}
	if v, name, _ := r.callee(expr); v == aMessage {
		r.loose = append(r.loose, r.place(expr.Pos(), fmt.Sprintf("localization function %s (%s) passed as a value",
			types.ExprString(expr), name)))
	}
}

// text evaluates an AST string expression, substituting %s for non-constant parts and reporting whether any part is non-constant.
func (r *reading) text(expr ast.Expr) (string, bool) {
	expr = ast.Unparen(expr)
	if typed, ok := r.info.Types[expr]; ok && typed.Value != nil && typed.Value.Kind() == constant.String {
		return constant.StringVal(typed.Value), false
	}
	if sum, ok := expr.(*ast.BinaryExpr); ok && sum.Op == token.ADD {
		left, holed := r.text(sum.X)
		right, holes := r.text(sum.Y)
		return left + right, holed || holes
	}
	return "%s", true
}

// registry extracts translatable field values from composite literals registered in Facts.Copy.
func (r *reading) registry(lit *ast.CompositeLit) {
	typed, ok := r.info.Types[lit]
	if !ok || typed.Type == nil {
		return
	}
	t := types.Unalias(typed.Type)
	if pointer, ok := t.(*types.Pointer); ok {
		t = types.Unalias(pointer.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return
	}
	fields := r.t.facts.Copy[named.Obj().Pkg().Path()+"."+named.Obj().Name()]
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || !slices.Contains(fields, key.Name) {
			continue
		}
		if words, ok := ast.Unparen(kv.Value).(*ast.CompositeLit); ok {
			for _, entry := range words.Elts {
				if pair, ok := entry.(*ast.KeyValueExpr); ok {
					r.copied(pair.Value)
				}
			}
			continue
		}
		r.copied(kv.Value)
	}
}

// copied records a single registry field string or template.
func (r *reading) copied(expr ast.Expr) {
	text, _ := r.text(expr)
	if strings.TrimSpace(strings.ReplaceAll(text, "%s", "")) == "" {
		return
	}
	r.texts = append(r.texts, Said{Key: text, At: r.place(expr.Pos(), "").At(), Domain: r.domain, Copy: true, Marked: lang.Marked(text)})
}

// leftOutside flags unwrapped user-facing sentences passed to error constructors or UI notification helpers.
func (r *reading) leftOutside(call *ast.CallExpr) {
	fun, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	at := -1
	switch fun.Sel.Name {
	case "New":
		if r.from(fun, "errors") {
			at = 0
		}
	case "Errorf":
		if r.from(fun, "fmt") {
			at = 0
		}
	case "NewError":
		at = 1
	case "Toast", "Fail", "Busy", "Notify", "Tell":
		at = 0
	case "TellIn":
		at = 1
	}
	if at < 0 || at >= len(call.Args) {
		return
	}
	if text, _ := r.text(call.Args[at]); sentence(text) {
		r.outside = append(r.outside, r.place(call.Lparen, fun.Sel.Name+" receives unwrapped user-facing string "+strconv.Quote(text)))
	}
}

// from reports whether sel resolves to a package-level function in importPath.
func (r *reading) from(sel *ast.SelectorExpr, importPath string) bool {
	fn, ok := r.info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != importPath {
		return false
	}
	signature, ok := fn.Type().(*types.Signature)
	return ok && signature.Recv() == nil
}

// sentence reports whether text looks like a user-facing sentence (capitalized with spaces).
func sentence(text string) bool {
	if text == "" || text == "%s" {
		return false
	}
	first := []rune(text)[0]
	return first >= 'A' && first <= 'Z' && strings.Contains(text, " ")
}
