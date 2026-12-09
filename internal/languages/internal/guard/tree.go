// Package guard reads the Go tree for every text icebath says and checks the bundled catalogs against it. A speaker is a folder of
// catalogs with a domains file, and the facts a speaker's tests give the guard tell it how that speaker says texts: its message libraries,
// the fields that hold registry copy and the domain for each source folder. The host and each frontend run the checks from their own test
// package with their own facts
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
	// The language library: it defines the language type, and its T, N, As and Errorf say messages
	Library = Module + "/pkg/lang"
	// The host's catalogs folder below the root
	Host = "internal/languages/locales"
	// Folder name for bundled catalogs, and the domains file beside the language folders in it
	catalogsName = "locales"
	domainsName  = "domains.yaml"
)

// A source folder and the domain file for its texts. Under each language in the speaker's catalogs folder, <domain>.yaml has every text
// the packages in the folder say, and for a package in several listed folders the longest folder decides. In a whole folder every text
// for people to read is a message or registry copy, its registry copy is in every language too, and the outside check guards it
type Domain struct {
	Folder string
	Domain string `yaml:"domain"`
	Whole  bool   `yaml:"whole"`
	// The speaker's catalogs folder below the root
	Catalogs string `yaml:"-"`
}

// A folder of catalogs below the root and the domains its domains file gives, the longest folder first
type Speaker struct {
	Catalogs string
	Domains  []Domain
}

// Reads the domains file in a catalogs folder below the root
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

// Orders domains with the longest folder first, and folders with equal length by name
func longestFirst(a, b Domain) int {
	return cmp.Or(len(b.Folder)-len(a.Folder), strings.Compare(a.Folder, b.Folder))
}

// Every speaker in the module: each catalogs folder with a domains file, found in the folders the go command sees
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

// Source folders the speaker's domains give, sorted
func (s Speaker) Folders() []string {
	var folders []string
	for _, d := range s.Domains {
		folders = append(folders, d.Folder)
	}
	slices.Sort(folders)
	return folders
}

// The facts for how a speaker says its texts, which the speaker's tests give the guard
type Facts struct {
	// Message libraries besides Library: their T, N, As and Errorf say messages, and they pass on the English they get
	Libraries []string
	// Fields with registry copy, by the type of the literal they are set in: its import path and name joined by a dot
	Copy map[string][]string
	// Source folders and their domains
	Domains []Domain
}

// Fields with registry copy in the host's registries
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

// A text the tree says: its key, the file:line it comes from, the domain for the folder, whether it is registry copy rather than a
// message, and whether its English, forms or context at the call site hold a key mark (lang.Marked)
type Said struct {
	Key, At      string
	Domain       Domain
	Copy, Marked bool
}

// A problem the guard reports: the file below the root, the line, and what is wrong there
type Finding struct {
	File string
	Line int
	Why  string
}

// Where the finding is, as file:line
func (f Finding) At() string { return f.File + ":" + strconv.Itoa(f.Line) }

func (f Finding) String() string { return f.At() + ": " + f.Why }

// The texts a tree says, each Go file typed in the first build that builds it. Loose has messages with English that is not constant and
// message functions passed as values, Untyped has calls by a message's name on a receiver no build types, and Outside has sentences given
// to a person outside a message in whole folders
type Tree struct {
	Root                    string
	Texts                   []Said
	Loose, Untyped, Outside []Finding
	// Files in the tree that do not parse, each with its place and the reason. The parse check reports them and the other checks skip
	Unread []string
	facts  Facts
	mu     sync.Mutex
}

// Finds the module root: the folder with go.mod at or above the folder the test runs in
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

// Why a check on the tree skips, empty when it can run: the tree could not be read, or a Go file in it does not parse
func Skip(t *Tree, err error) string {
	switch {
	case err != nil:
		return "the tree could not be read, which the parse check reports: " + err.Error()
	case len(t.Unread) > 0:
		return fmt.Sprintf("%d Go files in the tree do not parse, so the guard can't check what they say. The parse check lists them",
			len(t.Unread))
	}
	return ""
}

// Reads what the tree below a module folder says, all of the module when folder is empty, typing every Go file with go/types from
// source in the first build that builds it. Packages in or below a skip folder are not read for their texts. With only given, just the
// packages in or below its folders and the packages with a file importing one of the facts' libraries are read. Packages left out are
// still typed from their folders when a package read imports them
func Read(root, folder string, facts Facts, skip, only []string) (*Tree, error) {
	mod, err := readGoMod(root)
	if err != nil {
		return nil, err
	}
	goroot := goRoot()
	if goroot == "" {
		return nil, errors.New("the Go installation the tests run with can't be found")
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

// Whether a folder below the root is at or below one of the folders
func under(dir string, folders []string) bool {
	return slices.ContainsFunc(folders, func(folder string) bool { return dir == folder || strings.HasPrefix(dir, folder+"/") })
}

// The files to read for their texts: every file outside the skip folders, and with only given, just the files in its folders and in the
// folders with a file importing one of the facts' libraries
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

// The domain for a package folder, false when no domain covers it
func (t *Tree) domainOf(dir string) (Domain, bool) {
	for _, d := range t.facts.Domains {
		if dir == d.Folder || strings.HasPrefix(dir, d.Folder+"/") {
			return d, true
		}
	}
	return Domain{}, false
}

// Whether an import path is a message library: Library or one the facts give
func (t *Tree) library(importPath string) bool {
	return importPath == Library || slices.Contains(t.facts.Libraries, importPath)
}

// A Go file in the tree: its path and folder below the root, its source and syntax, the offset its package clause starts at, whether it
// imports C, and the index for the build it is typed in, -1 when no build builds it
type file struct {
	name, dir string
	src       []byte
	ast       *ast.File
	header    int
	cgo       bool
	target    int
}

// Whether the walk leaves out a folder below the root the way the go command does: a folder named with a leading dot or underscore,
// testdata, vendor and other modules, and when the whole module is walked, dev and the generated pkg/gen
func skipped(root, at, rel, name, folder string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" ||
		folder == "" && (rel == "dev" || rel == "pkg/gen") {
		return true
	}
	_, err := os.Stat(filepath.Join(at, "go.mod"))
	return err == nil && at != root
}

// Parses the Go files below a module folder, all of the module when folder is empty, the way the go command sees them, leaving out test
// files and the folders skipped would leave out. It also returns the files that do not parse, each with its place and the reason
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

// Adds the texts and findings from one file
func (t *Tree) add(r *reading) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Texts = append(t.Texts, r.texts...)
	t.Loose = append(t.Loose, r.loose...)
	t.Untyped = append(t.Untyped, r.untyped...)
	t.Outside = append(t.Outside, r.outside...)
}

// Puts the texts and findings in file and line order
func (t *Tree) sort() {
	byPlace := func(a, b Finding) int {
		return cmp.Or(strings.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), strings.Compare(a.Why, b.Why))
	}
	for _, list := range []*[]Finding{&t.Loose, &t.Untyped, &t.Outside} {
		slices.SortFunc(*list, byPlace)
	}
	slices.SortFunc(t.Texts, func(a, b Said) int { return cmp.Or(strings.Compare(a.At, b.At), strings.Compare(a.Key, b.Key)) })
}

// Reports each call by a message's name in a file no build builds, since nothing types it. A call on a package counts only for a message
// library, and Errorf counts only on a library, since a language has no Errorf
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
		if messageNames[name] {
			t.Untyped = append(t.Untyped, Finding{File: f.name, Line: fset.Position(call.Lparen).Line,
				Why: types.ExprString(call.Fun) + " may be a message, and no platform, cgo setting or tag set builds this file, so nothing " +
					"types it"})
		}
		return true
	})
}

// Whether a file imports a message library into its own scope
func (t *Tree) dotted(f *file) bool {
	for _, spec := range f.ast.Imports {
		imported, _ := strconv.Unquote(spec.Path.Value)
		if spec.Name != nil && spec.Name.Name == "." && t.library(imported) {
			return true
		}
	}
	return false
}

// Names for the message libraries' message functions, and for a language's message methods
var (
	messageNames = map[string]bool{"T": true, "N": true, "As": true, "Errorf": true}
	methodNames  = map[string]bool{"T": true, "N": true, "As": true}
)

// The guard's verdict on a called function
type verdict int

const (
	// No message: a function or method of anything but a message library or a language
	noMessage verdict = iota
	// A message: a message library's message function, a language's method, or a method on an interface or type parameter a language
	// satisfies
	aMessage
	// Called by a message's name on a receiver its build does not type, so the guard can't tell what it is
	mayBeMessage
)

// One tree file read with the types from its build
type reading struct {
	t    *Tree
	fset *token.FileSet
	f    *file
	info *types.Info
	// The type *lang.Language in this build, nil when the library did not type
	language types.Type
	// Why the build may leave something without a type, reported with each call the guard can't tell
	why    string
	domain Domain
	known  bool
	// In a message library, which passes on the English it gets, and in a file that imports a library into its own scope
	forwards, dotted        bool
	texts                   []Said
	loose, untyped, outside []Finding
}

// A finding at a place in the file
func (r *reading) place(pos token.Pos, why string) Finding {
	return Finding{File: r.f.name, Line: r.fset.Position(pos).Line, Why: why}
}

// Reads the file: its messages, the message functions it passes as values, the calls the guard can't tell, its registry copy, and in a
// whole folder the sentences given to a person outside a message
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
						r.outside = append(r.outside, r.place(result.Pos(), "a slash command answers "+strconv.Quote(text)+" outside a message"))
					}
				}
			}
		}
		return true
	}
	ast.Inspect(r.f.ast, visit)
}

// The guard's verdict on a function expression, the message name, and the count of arguments before the English, one for a method
// expression
func (r *reading) callee(fun ast.Expr) (verdict, string, int) {
	switch e := ast.Unparen(fun).(type) {
	case *ast.Ident:
		if obj := r.info.Uses[e]; obj != nil {
			return r.object(obj)
		}
		if messageNames[e.Name] && (r.dotted || r.forwards) {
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
				if r.t.library(name.Imported().Path()) && messageNames[e.Sel.Name] {
					return mayBeMessage, e.Sel.Name, 0
				}
				return noMessage, "", 0
			}
		}
		if !methodNames[e.Sel.Name] {
			return noMessage, "", 0
		}
		// A receiver typed without the method can't be a language, since a language has the method. An untyped receiver may be a language
		if typed, ok := r.info.Types[e.X]; ok && typed.Type != nil && !invalid(typed.Type) {
			return noMessage, "", 0
		}
		return mayBeMessage, e.Sel.Name, 0
	}
	return noMessage, "", 0
}

// Whether a type is the type a build gives an expression it can't type
func invalid(t types.Type) bool {
	basic, ok := t.(*types.Basic)
	return ok && basic.Kind() == types.Invalid
}

// The guard's verdict on the function or method an identifier names
func (r *reading) object(obj types.Object) (verdict, string, int) {
	fn, ok := obj.(*types.Func)
	if !ok || !messageNames[fn.Name()] {
		return noMessage, "", 0
	}
	signature, ok := fn.Type().(*types.Signature)
	if !ok {
		return noMessage, "", 0
	}
	if recv := signature.Recv(); recv != nil {
		if methodNames[fn.Name()] && isLanguage(recv.Type()) {
			return aMessage, fn.Name(), 0
		}
		return noMessage, "", 0
	}
	if fn.Pkg() != nil && r.t.library(fn.Pkg().Path()) {
		return aMessage, fn.Name(), 0
	}
	return noMessage, "", 0
}

// The guard's verdict on a selected method: a language's own method, one promoted from an embedded language, or a method on an interface
// or type parameter a language satisfies
func (r *reading) selected(sel *types.Selection) (verdict, string, int) {
	fn, ok := sel.Obj().(*types.Func)
	if !ok || !methodNames[fn.Name()] {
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

// Whether a value of the type may be a language: an interface a language implements, or a type parameter with a constraint a language
// satisfies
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

// Whether a type is the language type in the language library, or a pointer to it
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

// Reads a call: a message with its key when its build types it as one, otherwise a call that may be a message, which the guard can't tell
func (r *reading) call(call *ast.CallExpr) {
	v, name, skip := r.callee(call.Fun)
	switch v {
	case mayBeMessage:
		r.untyped = append(r.untyped, r.place(call.Lparen, fmt.Sprintf("%s may be a message, and %s, so the guard can't tell what it is",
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
				r.loose = append(r.loose, r.place(call.Lparen, "a message's English is not constant: "+strconv.Quote(value)))
			}
			return "", false
		}
		return value, true
	}
	var key string
	var marked bool
	// The formats the call says, and the index its arguments start at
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
	// A call that passes on a list of arguments passes as many as the list has, which the guard can't count
	if given := len(call.Args) - skip - first; !call.Ellipsis.IsValid() && !r.forwards {
		for _, format := range formats {
			if takes := lang.Takes(format); takes > given {
				r.loose = append(r.loose, r.place(call.Lparen, fmt.Sprintf("the message %s takes %d arguments and gets %d, so fmt writes an "+
					"error mark for each missing argument", strconv.Quote(format), takes, max(given, 0))))
				break
			}
		}
	}
	at := r.place(call.Lparen, "")
	if !r.known {
		at.Why = r.f.dir + " says messages, and no domains file gives it a domain"
		r.loose = append(r.loose, at)
		return
	}
	r.texts = append(r.texts, Said{Key: key, At: at.At(), Domain: r.domain, Marked: marked})
}

// Reports a message function or a language's message method passed as a value, since the guard can't read the English it gets later
func (r *reading) handedOn(expr ast.Expr) {
	if r.forwards {
		return
	}
	if v, name, _ := r.callee(expr); v == aMessage {
		r.loose = append(r.loose, r.place(expr.Pos(), fmt.Sprintf("%s, a message's %s, is passed as a value, so the guard can't read the "+
			"English it gets", types.ExprString(expr), name)))
	}
}

// An expression as text: a constant string unchanged, strings joined by + joined, and any other part a %s hole. Also whether it has a
// hole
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

// Reads the registry copy in a literal with a type that has copy fields, whether the type is written or left for its build to give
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

// One registry copy field, by its English or the template it is made from
func (r *reading) copied(expr ast.Expr) {
	text, _ := r.text(expr)
	if strings.TrimSpace(strings.ReplaceAll(text, "%s", "")) == "" {
		return
	}
	r.texts = append(r.texts, Said{Key: text, At: r.place(expr.Pos(), "").At(), Domain: r.domain, Copy: true, Marked: lang.Marked(text)})
}

// Reports a call that gives a person a sentence outside a message: errors.New and fmt.Errorf, connect errors, toasts, a hub's fail and
// busy lines, and notices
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
		r.outside = append(r.outside, r.place(call.Lparen, fun.Sel.Name+" gets "+strconv.Quote(text)+" outside a message"))
	}
}

// Whether a selector picks out a function in the package at an import path
func (r *reading) from(sel *ast.SelectorExpr, importPath string) bool {
	fn, ok := r.info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != importPath {
		return false
	}
	signature, ok := fn.Type().(*types.Signature)
	return ok && signature.Recv() == nil
}

// Whether a text reads as words to a person: it starts with a capital letter and has a space
func sentence(text string) bool {
	if text == "" || text == "%s" {
		return false
	}
	first := []rune(text)[0]
	return first >= 'A' && first <= 'Z' && strings.Contains(text, " ")
}
