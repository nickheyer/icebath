package kernelapp

import (
	"errors"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// targetOS lists every operating system checked by the headless boundary tests.
var targetOS = []string{"linux", "darwin", "windows"}

// module finds the repository root containing go.mod and parses its module path.
func module(t *testing.T) (root, name string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
					return dir, strings.TrimSpace(rest)
				}
			}
			t.Fatalf("%s does not declare a module path", filepath.Join(dir, "go.mod"))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found in ancestor directories")
		}
		dir = parent
	}
}

// buildContext returns a copy of build.Default for goos with tags appended.
func buildContext(goos string, tags ...string) build.Context {
	ctx := build.Default
	ctx.GOOS = goos
	ctx.BuildTags = append(slices.Clone(ctx.BuildTags), tags...)
	return ctx
}

// imports scans non-test Go files for one GOOS and build-tag set, returning the package import graph.
func imports(t *testing.T, root, name, goos string, tags ...string) map[string][]string {
	t.Helper()
	ctx := buildContext(goos, tags...)
	graph := map[string][]string{}
	files := token.NewFileSet()
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		base := entry.Name()
		if entry.IsDir() {
			hidden := strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_")
			if file != root && (hidden || base == "testdata" || base == "node_modules" || file == filepath.Join(root, "dev")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") {
			return nil
		}
		dir := filepath.Dir(file)
		match, err := ctx.MatchFile(dir, base)
		if err != nil {
			return err
		}
		if !match {
			return nil
		}
		parsed, err := parser.ParseFile(files, file, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return err
		}
		pkg := name
		if rel != "." {
			pkg = name + "/" + filepath.ToSlash(rel)
		}
		if _, exists := graph[pkg]; !exists {
			graph[pkg] = nil
		}
		for _, spec := range parsed.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if !slices.Contains(graph[pkg], imported) {
				graph[pkg] = append(graph[pkg], imported)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return graph
}

// forbidden returns a non-empty reason if pkg must not be imported by a headless package.
func forbidden(name, pkg string) string {
	switch {
	case strings.HasPrefix(pkg, "charm.land/"):
		return "the terminal toolkit"
	case pkg == "github.com/charmbracelet/ultraviolet" || strings.HasPrefix(pkg, "github.com/charmbracelet/ultraviolet/"):
		return "the terminal emulator library"
	case pkg == "github.com/charmbracelet/colorprofile" || strings.HasPrefix(pkg, "github.com/charmbracelet/colorprofile/"):
		return "the terminal color profile library"
	}
	rel, inside := strings.CutPrefix(pkg, name+"/")
	if !inside {
		return ""
	}
	switch {
	case rel == "pkg/tui" || strings.HasPrefix(rel, "pkg/tui/") || rel == "pkg/ui" || strings.HasPrefix(rel, "pkg/ui/"):
		return "the terminal kit"
	case rel == "pkg/term/emu" || strings.HasPrefix(rel, "pkg/term/emu/"):
		return "the terminal emulator"
	case rel == "internal/app":
		return "the terminal app"
	case !strings.HasPrefix(rel, "internal/"):
		return ""
	}
	// Exclude the internal/app/ prefix because the app package hosts its own headless facets there.
	if slices.Contains(strings.Split(strings.TrimPrefix(rel, "internal/app/"), "/"), "app") {
		return "a terminal app facet"
	}
	return ""
}

// headlessRoot reports whether pkg must stay free of terminal UI dependencies.
func headlessRoot(name, pkg string) bool {
	rel, inside := strings.CutPrefix(pkg, name+"/")
	if !inside {
		return false
	}
	switch {
	case strings.HasPrefix(rel, "pkg/"):
		if rel == "pkg/tui" || strings.HasPrefix(rel, "pkg/tui/") ||
			rel == "pkg/ui" || strings.HasPrefix(rel, "pkg/ui/") ||
			rel == "pkg/term/emu" || strings.HasPrefix(rel, "pkg/term/emu/") {
			return false
		}
		return true
	case strings.HasPrefix(rel, "internal/"):
		if rel == "internal/app" || slices.Contains(strings.Split(rel, "/"), "app") {
			return false
		}
		return true
	}
	return false
}

// reached performs a BFS from from and returns shortest import chains to any forbidden package.
// Packages already proven clean in safe are skipped; when from reaches nothing forbidden, every visited package is added to safe.
func reached(graph map[string][]string, name, from string, safe map[string]bool) []string {
	if safe[from] {
		return nil
	}
	parent := map[string]string{from: ""}
	queue := []string{from}
	var found []string
	for len(queue) > 0 {
		pkg := queue[0]
		queue = queue[1:]
		for _, imported := range graph[pkg] {
			if safe[imported] {
				continue
			}
			if _, seen := parent[imported]; seen {
				continue
			}
			parent[imported] = pkg
			why := forbidden(name, imported)
			if why == "" {
				queue = append(queue, imported)
				continue
			}
			var chain []string
			for at := imported; at != ""; at = parent[at] {
				chain = append(chain, at)
			}
			slices.Reverse(chain)
			found = append(found, why+": "+strings.Join(chain, " -> "))
		}
	}
	if len(found) == 0 && safe != nil {
		for pkg := range parent {
			safe[pkg] = true
		}
	}
	return found
}

// canReach reports whether target is transitively reachable from from in graph.
func canReach(graph map[string][]string, from, target string) bool {
	seen := map[string]bool{from: true}
	queue := []string{from}
	for len(queue) > 0 {
		pkg := queue[0]
		queue = queue[1:]
		for _, imported := range graph[pkg] {
			if imported == target {
				return true
			}
			if !seen[imported] {
				seen[imported] = true
				queue = append(queue, imported)
			}
		}
	}
	return false
}

// TestHeadlessPackagesNeverReachTheTerminalApp verifies that every non-UI pkg/ package and every non-app internal/ package never
// transitively imports terminal UI packages across linux, darwin, and windows, with and without goolm.
func TestHeadlessPackagesNeverReachTheTerminalApp(t *testing.T) {
	root, name := module(t)
	tagSets := [][]string{
		nil,
		{"goolm"},
	}
	mustExist := []string{
		name + "/internal/kernel",
		name + "/internal/plugins/defaults",
		name + "/pkg/harness",
		name + "/pkg/term",
	}
	for _, goos := range targetOS {
		for _, tagSet := range tagSets {
			graph := imports(t, root, name, goos, tagSet...)
			var roots []string
			for pkg := range graph {
				if headlessRoot(name, pkg) {
					roots = append(roots, pkg)
				}
			}
			slices.Sort(roots)
			for _, required := range mustExist {
				if !slices.Contains(roots, required) {
					t.Fatalf("required headless root %s missing from graph (goos=%s tags=%v)", required, goos, tagSet)
				}
			}
			safe := map[string]bool{}
			for _, from := range roots {
				for _, chain := range reached(graph, name, from, safe) {
					t.Errorf("%s (goos=%s tags=%v) reaches %s", from, goos, tagSet, chain)
				}
			}
		}
	}
}

// TestHeadlessBinaryNeverReachesTheTerminalApp verifies that cmd/icebath built with headless never transitively imports terminal UI
// packages across linux, darwin, and windows, with and without goolm.
func TestHeadlessBinaryNeverReachesTheTerminalApp(t *testing.T) {
	root, name := module(t)
	tagSets := [][]string{
		{"headless"},
		{"headless", "goolm"},
	}
	for _, goos := range targetOS {
		for _, tagSet := range tagSets {
			graph := imports(t, root, name, goos, tagSet...)
			from := name + "/cmd/icebath"
			if len(graph[from]) == 0 {
				t.Fatalf("package %s not found in import graph (goos=%s tags=%v)", from, goos, tagSet)
			}
			for _, chain := range reached(graph, name, from, nil) {
				t.Errorf("%s (goos=%s tags=%v) reaches %s", from, goos, tagSet, chain)
			}
		}
	}
}

// TestDefaultBinaryReachesTerminalFrontend is a positive control verifying that default builds of cmd/icebath reach internal/kernel/app.
func TestDefaultBinaryReachesTerminalFrontend(t *testing.T) {
	root, name := module(t)
	from := name + "/cmd/icebath"
	target := name + "/internal/kernel/app"
	for _, goos := range targetOS {
		for _, tagSet := range [][]string{nil, {"goolm"}} {
			graph := imports(t, root, name, goos, tagSet...)
			if !canReach(graph, from, target) {
				t.Errorf("%s (goos=%s tags=%v) does not reach %s", from, goos, tagSet, target)
			}
		}
	}
}

// TestHeadlessFrontendFileSelection verifies build-tag file selection for cmd/icebath and checks that each selected file declares
// func newFrontend() harness.Frontend.
func TestHeadlessFrontendFileSelection(t *testing.T) {
	root, _ := module(t)
	cmdDir := filepath.Join(root, "cmd", "icebath")

	cases := []struct {
		name     string
		tags     []string
		selected string
		excluded string
	}{
		{"headless", []string{"headless"}, "frontend_headless.go", "frontend_tui.go"},
		{"default", nil, "frontend_tui.go", "frontend_headless.go"},
	}
	for _, goos := range targetOS {
		for _, tc := range cases {
			ctx := buildContext(goos, tc.tags...)
			wantTrue, err := ctx.MatchFile(cmdDir, tc.selected)
			if err != nil {
				t.Fatalf("%s (%s): MatchFile(%s) error: %v", tc.name, goos, tc.selected, err)
			}
			wantFalse, err := ctx.MatchFile(cmdDir, tc.excluded)
			if err != nil {
				t.Fatalf("%s (%s): MatchFile(%s) error: %v", tc.name, goos, tc.excluded, err)
			}
			if !wantTrue || wantFalse {
				t.Fatalf("%s (%s): MatchFile(%s)=%v, MatchFile(%s)=%v; want true, false",
					tc.name, goos, tc.selected, wantTrue, tc.excluded, wantFalse)
			}
			assertNewFrontendDecl(t, filepath.Join(cmdDir, tc.selected))
		}
	}
}

// assertNewFrontendDecl parses path and verifies it declares func newFrontend() harness.Frontend.
func assertNewFrontendDecl(t *testing.T, path string) {
	t.Helper()
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "newFrontend" {
			continue
		}
		if fn.Type.Params != nil && len(fn.Type.Params.List) != 0 {
			t.Fatalf("%s: newFrontend must take no parameters", path)
		}
		if fn.Type.Results == nil || len(fn.Type.Results.List) != 1 || len(fn.Type.Results.List[0].Names) > 1 {
			t.Fatalf("%s: newFrontend must return exactly one result", path)
		}
		sel, ok := fn.Type.Results.List[0].Type.(*ast.SelectorExpr)
		if !ok {
			t.Fatalf("%s: newFrontend result is %T, want selector harness.Frontend", path, fn.Type.Results.List[0].Type)
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok || pkgIdent.Name != "harness" || sel.Sel.Name != "Frontend" {
			t.Fatalf("%s: newFrontend returns %v.%s, want harness.Frontend", path, sel.X, sel.Sel.Name)
		}
		return
	}
	t.Fatalf("%s does not declare func newFrontend() harness.Frontend", path)
}

// unloadedImporter refuses non-builtin imports when loading harness package signatures from source.
type unloadedImporter struct{}

func (unloadedImporter) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	return nil, errors.New("not loaded")
}

// headlessCmdImporter loads pkg/harness from source for type-checking cmd/icebath under headless tags.
type headlessCmdImporter struct {
	root   string
	module string
	ctx    build.Context
	fset   *token.FileSet
	std    types.Importer
	cache  map[string]*types.Package
}

func (imp *headlessCmdImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := imp.cache[path]; ok {
		return pkg, nil
	}
	if path == imp.module+"/pkg/harness" {
		dir := filepath.Join(imp.root, "pkg", "harness")
		files, err := parseMatchedFiles(imp.fset, imp.ctx, dir)
		if err != nil {
			return nil, err
		}
		conf := types.Config{
			IgnoreFuncBodies: true,
			Importer:         unloadedImporter{},
			Error:            func(error) {},
		}
		pkg, _ := conf.Check(path, imp.fset, files, nil)
		if pkg == nil || pkg.Scope().Lookup("Frontend") == nil || pkg.Scope().Lookup("Main") == nil {
			return nil, errors.New("pkg/harness did not declare Frontend and Main")
		}
		imp.cache[path] = pkg
		return pkg, nil
	}
	if strings.HasPrefix(path, imp.module+"/") {
		return nil, errors.New("unexpected module import in headless cmd/icebath: " + path)
	}
	return imp.std.Import(path)
}

// parseMatchedFiles parses every non-test Go file in dir matched by ctx.
func parseMatchedFiles(fset *token.FileSet, ctx build.Context, dir string) ([]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		ok, err := ctx.MatchFile(dir, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		parsed, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			return nil, err
		}
		files = append(files, parsed)
	}
	return files, nil
}

// TestHeadlessBinaryTypeChecks verifies that cmd/icebath type-checks cleanly under headless and headless+goolm across all target OSes.
func TestHeadlessBinaryTypeChecks(t *testing.T) {
	root, name := module(t)
	cmdDir := filepath.Join(root, "cmd", "icebath")

	for _, goos := range targetOS {
		for _, tagSet := range [][]string{{"headless"}, {"headless", "goolm"}} {
			fset := token.NewFileSet()
			ctx := buildContext(goos, tagSet...)
			files, err := parseMatchedFiles(fset, ctx, cmdDir)
			if err != nil {
				t.Fatalf("parse cmd/icebath (goos=%s tags=%v): %v", goos, tagSet, err)
			}
			if len(files) < 2 {
				t.Fatalf("expected main.go and frontend_headless.go (goos=%s tags=%v), got %d files", goos, tagSet, len(files))
			}
			imp := &headlessCmdImporter{
				root:   root,
				module: name,
				ctx:    ctx,
				fset:   fset,
				std:    importer.ForCompiler(fset, "source", nil),
				cache:  map[string]*types.Package{},
			}
			conf := types.Config{Importer: imp}
			if _, err := conf.Check(name+"/cmd/icebath", fset, files, nil); err != nil {
				t.Errorf("type-check cmd/icebath (goos=%s tags=%v) failed: %v", goos, tagSet, err)
			}
		}
	}
}

// TestHeadlessFilesNeverMentionTheTerminalKit verifies that non-app Go files under cmd, internal, and pkg/harness do not mention terminal UI
// package paths or toolkit names.
func TestHeadlessFilesNeverMentionTheTerminalKit(t *testing.T) {
	root, _ := module(t)
	words := []string{"pkg/tui", "pkg/ui", "pkg/term/emu", "bubbletea", "charm.land/", "ultraviolet", "colorprofile", "internal/kernel/app"}
	for _, top := range []string{"cmd", "internal", filepath.Join("pkg", "harness")} {
		err := filepath.WalkDir(filepath.Join(root, top), func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "app" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(entry.Name(), ".go") {
				return nil
			}
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			slashed := filepath.ToSlash(rel)
			for i, line := range strings.Split(string(data), "\n") {
				for _, word := range words {
					if word == "internal/kernel/app" && slashed == "cmd/icebath/frontend_tui.go" {
						continue
					}
					if strings.Contains(line, word) {
						t.Errorf("%s:%d mentions %s outside an app folder: %s", slashed, i+1, word, strings.TrimSpace(line))
						break
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
