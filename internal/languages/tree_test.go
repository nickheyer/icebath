package languages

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
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Import paths the messages are made through, and the folder of the bundled catalogs below the root of the module
const (
	module     = "github.com/nickheyer/icebath/v2"
	langPath   = module + "/pkg/lang"
	uiLang     = module + "/pkg/ui/lang"
	localesDir = "internal/languages/locales"
)

// A text the tree says: its key, where it is said as file:line, the folder's domain, whether it is registry copy rather than a message, and
// whether its English, forms or context as the site wrote them hold a character the marks of a key are made of (lang.Marked)
type said struct {
	key, at, dir string
	copy, marked bool
}

// Something the guard reports: the file below the root, the line, and what is wrong there
type finding struct {
	file string
	line int
	why  string
}

// Where the finding is, as file:line
func (f finding) at() string { return f.file + ":" + strconv.Itoa(f.line) }

func (f finding) String() string { return f.at() + ": " + f.why }

// What the tree says, read once for every test, each Go file typed in the first build that builds it: its messages and registry copy;
// the messages whose English is not constant or that are handed on as values; the calls by the name of a message on something no build
// types; the sentences handed to a person outside a message in whole folders
type tree struct {
	root    string
	domains []domain
	mu      sync.Mutex
	texts   []said
	loose   []finding
	untyped []finding
	outside []finding
	// Files of the tree that do not parse, each with where and why, which TestEveryGoFileParses names and the other tests skip on
	unread []string
}

// A folder and the domain file its texts are kept in, and whether every text a person reads in it is a message or registry copy
type domain struct {
	Folder string
	Domain string `yaml:"domain"`
	Whole  bool   `yaml:"whole"`
}

var read = sync.OnceValues(func() (*tree, error) {
	root, err := moduleRoot()
	if err != nil {
		return nil, err
	}
	domains, err := readDomains(root)
	if err != nil {
		return nil, err
	}
	return readAt(root, "", domains)
})

// Folder of go.mod above the folder the test runs in
func moduleRoot() (string, error) {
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

// Folders and their domains, the longest folder first
func readDomains(root string) ([]domain, error) {
	data, err := os.ReadFile(filepath.Join(root, localesDir, Domains))
	if err != nil {
		return nil, err
	}
	var listed map[string]domain
	if err := yaml.Unmarshal(data, &listed); err != nil {
		return nil, err
	}
	var out []domain
	for folder, d := range listed {
		d.Folder = folder
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b domain) int { return len(b.Folder) - len(a.Folder) })
	return out, nil
}

// Domain of the folder of a package, false for one domains.yaml names no domain for
func (t *tree) domainOf(dir string) (domain, bool) {
	for _, d := range t.domains {
		if dir == d.Folder || strings.HasPrefix(dir, d.Folder+"/") {
			return d, true
		}
	}
	return domain{}, false
}

// A Go file of the tree: its path and folder below the root, its source and syntax, where its package clause starts, whether it imports
// C, and the index of the build it is typed in, -1 for a file no build builds
type file struct {
	name, dir string
	src       []byte
	ast       *ast.File
	header    int
	cgo       bool
	target    int
}

// The Go files below a folder of the module, all of the module when folder is empty, as the go command sees them: test files, files and
// folders named with a leading dot or underscore, testdata, vendor and other modules left out, and of the whole module dev and the
// generated pkg/gen; with the files that do not parse, each with where and why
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
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" ||
				folder == "" && (rel == "dev" || rel == "pkg/gen") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(at, "go.mod")); err == nil {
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

// Reads the tree below a folder of the module at root, all of the module when folder is empty, for the catalogs: every Go file typed with
// go/types from source in the first build that builds it, its imports read from the tree, the toolchain and the module cache
func readAt(root, folder string, domains []domain) (*tree, error) {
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
	t := &tree{root: root, domains: domains, unread: unread}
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

// Takes in what one file says
func (t *tree) add(r *reading) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.texts = append(t.texts, r.texts...)
	t.loose = append(t.loose, r.loose...)
	t.untyped = append(t.untyped, r.untyped...)
	t.outside = append(t.outside, r.outside...)
}

// Puts what the tree says in the order of its files and lines
func (t *tree) sort() {
	byPlace := func(a, b finding) int {
		return cmp.Or(strings.Compare(a.file, b.file), cmp.Compare(a.line, b.line), strings.Compare(a.why, b.why))
	}
	for _, list := range []*[]finding{&t.loose, &t.untyped, &t.outside} {
		slices.SortFunc(*list, byPlace)
	}
	slices.SortFunc(t.texts, func(a, b said) int { return cmp.Or(strings.Compare(a.at, b.at), strings.Compare(a.key, b.key)) })
}

// A file no build builds, which nothing types: each call by the name of a message is reported, but on a package other than the
// language libraries and, as no language has Errorf, Errorf on anything but those
func (t *tree) unbuilt(fset *token.FileSet, f *file) {
	names := map[string]string{}
	for _, spec := range f.ast.Imports {
		imported, _ := strconv.Unquote(spec.Path.Value)
		name := path.Base(imported)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = imported
	}
	inLang := f.dir == strings.TrimPrefix(langPath, module+"/") || f.dir == strings.TrimPrefix(uiLang, module+"/")
	ast.Inspect(f.ast, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch fun := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			if !inLang && !dotted(f) {
				return true
			}
			name = fun.Name
		case *ast.SelectorExpr:
			name = fun.Sel.Name
			if x, ok := ast.Unparen(fun.X).(*ast.Ident); ok {
				if imported, ok := names[x.Name]; ok {
					if imported != langPath && imported != uiLang {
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
			t.untyped = append(t.untyped, finding{file: f.name, line: fset.Position(call.Lparen).Line,
				why: types.ExprString(call.Fun) + " may be a message, and no build of any platform, cgo setting and tags builds this file, " +
					"so nothing types it"})
		}
		return true
	})
}

// Whether a file imports a language library into its own scope
func dotted(f *file) bool {
	for _, spec := range f.ast.Imports {
		imported, _ := strconv.Unquote(spec.Path.Value)
		if spec.Name != nil && spec.Name.Name == "." && (imported == langPath || imported == uiLang) {
			return true
		}
	}
	return false
}

// Names of the functions of the language libraries that make messages, and of the methods of a language that do
var (
	messageNames = map[string]bool{"T": true, "N": true, "As": true, "Errorf": true}
	methodNames  = map[string]bool{"T": true, "N": true, "As": true}
)

// What a called function is to the catalogs
type verdict int

const (
	// No message: a function or method of anything but a language library or a language
	noMessage verdict = iota
	// A message: a message function of pkg/lang or pkg/ui/lang, a method of a language, or the method of an interface or type parameter
	// a language satisfies
	aMessage
	// Named as a message on something its build does not type, so it can't be told
	mayBeMessage
)

// One file of the tree read with the types of its build
type reading struct {
	fset *token.FileSet
	f    *file
	info *types.Info
	// *lang.Language as the build types it, nil when the library did not type
	language types.Type
	// Why the build may leave something without a type, said with each call it can't tell
	why    string
	domain domain
	known  bool
	// In a package that hands on the English it is given, and in a file that imports a language library into its own scope
	forwards, dotted        bool
	texts                   []said
	loose, untyped, outside []finding
}

// A finding at a place in the file
func (r *reading) place(pos token.Pos, why string) finding {
	return finding{file: r.f.name, line: r.fset.Position(pos).Line, why: why}
}

// Reads the file: its messages, the message functions it hands on as values, the calls it can't tell, its registry copy, and in a whole
// folder the sentences handed to a person outside a message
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

// What a function expression is to the catalogs: its name, and how many arguments come before the English, one for a method expression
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
				if imported := name.Imported().Path(); (imported == langPath || imported == uiLang) && messageNames[e.Sel.Name] {
					return mayBeMessage, e.Sel.Name, 0
				}
				return noMessage, "", 0
			}
		}
		if !methodNames[e.Sel.Name] {
			return noMessage, "", 0
		}
		// A receiver typed without the method is no language, which has it; one without a type may be one
		if typed, ok := r.info.Types[e.X]; ok && typed.Type != nil && !invalid(typed.Type) {
			return noMessage, "", 0
		}
		return mayBeMessage, e.Sel.Name, 0
	}
	return noMessage, "", 0
}

// Whether a type is the one a build gives what it can't type
func invalid(t types.Type) bool {
	basic, ok := t.(*types.Basic)
	return ok && basic.Kind() == types.Invalid
}

// What a function or method an identifier names is to the catalogs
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
	if fn.Pkg() != nil && (fn.Pkg().Path() == langPath || fn.Pkg().Path() == uiLang) {
		return aMessage, fn.Name(), 0
	}
	return noMessage, "", 0
}

// What a selected method is to the catalogs: a language's own, promoted from a language it embeds, or of an interface or type parameter a
// language satisfies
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

// Whether a value of the type may be a language: an interface a language implements, or a type parameter whose constraint a language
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

// Whether a type is a language of pkg/lang, or a pointer to one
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
	return obj.Pkg() != nil && obj.Pkg().Path() == langPath && obj.Name() == "Language"
}

// A call: a message with its key when its build types it as one, else a call that may be one, which can't be told
func (r *reading) call(call *ast.CallExpr) {
	v, name, skip := r.callee(call.Fun)
	switch v {
	case mayBeMessage:
		r.untyped = append(r.untyped, r.place(call.Lparen, fmt.Sprintf("%s may be a message, and %s, so it can't be told",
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
				r.loose = append(r.loose, r.place(call.Lparen, "the English of a message is not constant: "+strconv.Quote(value)))
			}
			return "", false
		}
		return value, true
	}
	var key string
	var marked bool
	// The formats the call says and where its arguments start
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
	// A call that hands on a list of arguments hands as many as the list holds, which can't be read here
	if handed := len(call.Args) - skip - first; !call.Ellipsis.IsValid() && !r.forwards {
		for _, format := range formats {
			if takes := lang.Takes(format); takes > handed {
				r.loose = append(r.loose, r.place(call.Lparen, fmt.Sprintf("the message %s takes %d arguments and is handed %d, so fmt writes "+
					"what is missing in their place", strconv.Quote(format), takes, max(handed, 0))))
				break
			}
		}
	}
	at := r.place(call.Lparen, "")
	if !r.known {
		at.why = r.f.dir + " says messages and domains.yaml names no domain for it"
		r.loose = append(r.loose, at)
		return
	}
	r.texts = append(r.texts, said{key: key, at: at.at(), dir: r.domain.Domain, marked: marked})
}

// A message function or a language's method handed on as a value, whose English is given where it can't be read
func (r *reading) handedOn(expr ast.Expr) {
	if r.forwards {
		return
	}
	if v, name, _ := r.callee(expr); v == aMessage {
		r.loose = append(r.loose, r.place(expr.Pos(), fmt.Sprintf("%s, a message's %s, is handed on as a value, so the English it is given "+
			"can't be read", types.ExprString(expr), name)))
	}
}

// An expression as text: a constant string as it is, strings joined by + joined, any other part a %s hole; whether it holds a hole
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

// Registry copy by the type of the literal that holds it: the fields that hold copy
var copyFields = map[string][]string{
	module + "/internal/config.Section":   {"Title", "About"},
	module + "/internal/config.Setting":   {"Title", "About", "Help", "Zero", "Counts", "Null"},
	module + "/internal/config.Option":    {"Title", "About"},
	module + "/internal/config.Entry":     {"Noun", "Name"},
	module + "/internal/config.GroupInfo": {"Title"},
	module + "/pkg/tui.Screen":            {"Title", "Short", "Where"},
	module + "/pkg/ui/keys.Action":        {"Label", "Doc"},
	module + "/internal/slash.Command":    {"Help"},
	module + "/internal/tools.Def":        {"Title", "About"},
	module + "/internal/doctor.Check":     {"Title"},
	module + "/internal/doctor.AreaInfo":  {"Title"},
	module + "/internal/security.Check":   {"Title"},
	module + "/internal/status.Section":   {"Title"},
	module + "/internal/runner.Service":   {"Title", "About"},
	module + "/internal/backup.Kept":      {"Title"},
	"github.com/spf13/cobra.Command":      {"Short", "Long"},
}

// Registry copy of a literal whose type, written or left for its build to give it, holds copy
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
	fields := copyFields[named.Obj().Pkg().Path()+"."+named.Obj().Name()]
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

// One field of registry copy, by its English or the template it is made from
func (r *reading) copied(expr ast.Expr) {
	text, _ := r.text(expr)
	if strings.TrimSpace(strings.ReplaceAll(text, "%s", "")) == "" {
		return
	}
	r.texts = append(r.texts, said{key: text, at: r.place(expr.Pos(), "").at(), dir: r.domain.Domain, copy: true, marked: lang.Marked(text)})
}

// Calls that hand a person a sentence outside a message: errors.New and fmt.Errorf, the errors of connect, toasts, the fails and busy
// lines of hubs, notices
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
		r.outside = append(r.outside, r.place(call.Lparen, fun.Sel.Name+" is handed "+strconv.Quote(text)+" outside a message"))
	}
}

// Whether a selector names a function of the package of an import path
func (r *reading) from(sel *ast.SelectorExpr, importPath string) bool {
	fn, ok := r.info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != importPath {
		return false
	}
	signature, ok := fn.Type().(*types.Signature)
	return ok && signature.Recv() == nil
}

// Whether a text reads as words to a person: it starts with a capital letter and holds a space
func sentence(text string) bool {
	if text == "" || text == "%s" {
		return false
	}
	first := []rune(text)[0]
	return first >= 'A' && first <= 'Z' && strings.Contains(text, " ")
}

// The bundled catalogs file by file: language, then file name, then the catalog
type files map[string]map[string]lang.Catalog

// The bundled catalogs, and the files that do not read, each with where and why
func loadCatalogs(root string) (files, []string) {
	out := files{}
	var problems []string
	dir := filepath.Join(root, localesDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out, []string{err.Error()}
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		out[entry.Name()] = map[string]lang.Catalog{}
		names, _ := os.ReadDir(filepath.Join(dir, entry.Name()))
		for _, name := range names {
			at := localesDir + "/" + entry.Name() + "/" + name.Name()
			data, err := os.ReadFile(filepath.Join(dir, entry.Name(), name.Name()))
			if err != nil {
				problems = append(problems, at+": "+err.Error())
				continue
			}
			catalog, err := lang.Parse(data)
			if err != nil {
				problems = append(problems, at+": "+err.Error())
				continue
			}
			out[entry.Name()][strings.TrimSuffix(name.Name(), ".yaml")] = catalog
		}
	}
	return out, problems
}

// The bundled catalogs file by file for a test that checks what they hold, the test skipped while a file does not read, which
// TestCatalogFilesAreWhole alone names
func readCatalogs(t *testing.T, root string) files {
	t.Helper()
	catalogs, problems := loadCatalogs(root)
	if len(problems) > 0 {
		t.Skipf("%d catalog files do not read; TestCatalogFilesAreWhole names them", len(problems))
	}
	return catalogs
}

// The tree as the tests read it, the test failing when it does not read; a test skipped while a file of the tree does not parse, which
// TestEveryGoFileParses alone names, so one broken file is one failure
func readTree(t *testing.T) *tree {
	t.Helper()
	tr, err := read()
	if err != nil {
		t.Skipf("the tree could not be read, which TestEveryGoFileParses says")
	}
	if len(tr.unread) > 0 {
		t.Skipf("%d Go files of the tree do not parse, so what they say can't be checked; TestEveryGoFileParses names them",
			len(tr.unread))
	}
	return tr
}
