package kernelapp

import (
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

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

// imports scans non-test Go files across linux, darwin, and windows with default tags plus goolm and returns the package import graph.
func imports(t *testing.T, root, name string) map[string][]string {
	t.Helper()
	var contexts []build.Context
	for _, system := range []string{"linux", "darwin", "windows"} {
		ctx := build.Default
		ctx.GOOS = system
		ctx.BuildTags = append(slices.Clone(ctx.BuildTags), "goolm")
		contexts = append(contexts, ctx)
	}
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
		built := false
		for _, ctx := range contexts {
			match, err := ctx.MatchFile(dir, base)
			if err != nil {
				return err
			}
			built = built || match
		}
		if !built {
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
	if strings.HasPrefix(pkg, "charm.land/bubbletea/") {
		return "the terminal toolkit"
	}
	rel, inside := strings.CutPrefix(pkg, name+"/")
	if !inside {
		return ""
	}
	switch {
	case rel == "pkg/tui" || strings.HasPrefix(rel, "pkg/tui/") || rel == "pkg/ui" || strings.HasPrefix(rel, "pkg/ui/"):
		return "the terminal kit"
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

// reached performs a BFS from from and returns shortest import chains to any forbidden package.
func reached(graph map[string][]string, name, from string) []string {
	parent := map[string]string{from: ""}
	queue := []string{from}
	var found []string
	for len(queue) > 0 {
		pkg := queue[0]
		queue = queue[1:]
		for _, imported := range graph[pkg] {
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
	return found
}

// TestHeadlessPackagesNeverReachTheTerminalApp verifies that headless kernel and built-in plugin registries never transitively import
// terminal UI packages.
func TestHeadlessPackagesNeverReachTheTerminalApp(t *testing.T) {
	root, name := module(t)
	graph := imports(t, root, name)
	for _, from := range []string{name + "/internal/kernel", name + "/internal/plugins/defaults"} {
		if len(graph[from]) == 0 {
			t.Fatalf("package %s not found in import graph", from)
		}
		for _, chain := range reached(graph, name, from) {
			t.Errorf("%s reaches %s", from, chain)
		}
	}
}

// TestHeadlessFilesNeverMentionTheTerminalKit verifies that non-app Go files under cmd and internal do not mention terminal UI package
// paths or toolkit names.
func TestHeadlessFilesNeverMentionTheTerminalKit(t *testing.T) {
	root, _ := module(t)
	words := []string{"pkg/tui", "pkg/ui", "bubbletea"}
	for _, top := range []string{"cmd", "internal"} {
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
			for i, line := range strings.Split(string(data), "\n") {
				for _, word := range words {
					if strings.Contains(line, word) {
						t.Errorf("%s:%d mentions %s outside an app folder: %s", filepath.ToSlash(rel), i+1, word, strings.TrimSpace(line))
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
