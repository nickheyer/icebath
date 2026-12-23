package hooks

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Module and hooks package import paths.
const (
	modulePath = "github.com/lotekrelay/icebath/v2"
	hostPath   = modulePath + "/internal/hooks"
)

// sources tracks per-package built event points, declared Site points, and packages with Fires method references.
type sources struct {
	built, sited map[string]map[string]bool
	read         map[string]bool
}

// pointNames parses hook point constant names and values from hooks.go.
func pointNames(t *testing.T) map[string]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "hooks.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, decl := range file.Decls {
		block, ok := decl.(*ast.GenDecl)
		if !ok || block.Tok != token.CONST {
			continue
		}
		for _, spec := range block.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range value.Names {
				if i >= len(value.Values) {
					continue
				}
				written, ok := value.Values[i].(*ast.BasicLit)
				if !ok || written.Kind != token.STRING {
					continue
				}
				if text, err := strconv.Unquote(written.Value); err == nil {
					if _, known := points()[text]; known {
						names[name.Name] = text
					}
				}
			}
		}
	}
	return names
}

// readSources inspects non-test, non-generated Go files importing hooks for event literals, Site declarations, and Fires references.
func readSources(t *testing.T, names, events map[string]string) sources {
	t.Helper()
	out := sources{built: map[string]map[string]bool{}, sited: map[string]map[string]bool{}, read: map[string]bool{}}
	mark := func(into map[string]map[string]bool, dir, point string) {
		if into[dir] == nil {
			into[dir] = map[string]bool{}
		}
		into[dir][point] = true
	}
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	for _, top := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if entry.IsDir() {
				if rel == "pkg/gen" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			source, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			if !bytes.Contains(source, []byte(strconv.Quote(hostPath))) {
				return nil
			}
			parsed, err := parser.ParseFile(fset, file, source, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			dir := path.Dir(rel)
			// Map local import aliases to package import paths.
			imports := map[string]string{}
			for _, spec := range parsed.Imports {
				target, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					continue
				}
				name := path.Base(target)
				if spec.Name != nil {
					name = spec.Name.Name
				}
				imports[name] = target
			}
			// Resolve selector expressions referencing the hooks package (for example, hooks.Site).
			hosted := func(expr ast.Expr) (string, bool) {
				selected, ok := expr.(*ast.SelectorExpr)
				if !ok {
					return "", false
				}
				from, ok := selected.X.(*ast.Ident)
				if !ok || imports[from.Name] != hostPath {
					return "", false
				}
				return selected.Sel.Name, true
			}
			site := func(written *ast.CompositeLit) {
				for _, element := range written.Elts {
					pair, ok := element.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if key, ok := pair.Key.(*ast.Ident); !ok || key.Name != "Point" {
						continue
					}
					name, _ := hosted(pair.Value)
					point, known := names[name]
					if !known {
						t.Errorf("%s declares a Site without using a hooks point constant", fset.Position(pair.Pos()))
						continue
					}
					mark(out.sited, dir, point)
				}
			}
			var open []ast.Node
			inside := 0
			ast.Inspect(parsed, func(n ast.Node) bool {
				if n == nil {
					switch open[len(open)-1].(type) {
					case *ast.FuncDecl, *ast.FuncLit:
						inside--
					}
					open = open[:len(open)-1]
					return true
				}
				open = append(open, n)
				switch node := n.(type) {
				case *ast.FuncDecl, *ast.FuncLit:
					inside++
				case *ast.SelectorExpr:
					if from, ok := node.X.(*ast.Ident); ok && node.Sel.Name == "Fires" {
						if target, imported := imports[from.Name]; imported {
							out.read[target] = true
						}
					}
				case *ast.CompositeLit:
					if list, ok := node.Type.(*ast.ArrayType); ok {
						if name, ok := hosted(list.Elt); ok && name == "Site" {
							for _, element := range node.Elts {
								if each, ok := element.(*ast.CompositeLit); ok {
									site(each)
								}
							}
						}
						return true
					}
					name, ok := hosted(node.Type)
					switch {
					case !ok:
					case name == "Site":
						site(node)
					case inside > 0:
						if point, known := events[name]; known {
							mark(out.built, dir, point)
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestEveryPointIsFired(t *testing.T) {
	names := pointNames(t)
	if len(names) != len(points()) {
		t.Fatalf("hooks.go defines %d point constants, but points map declares %d", len(names), len(points()))
	}
	// Verify every hook point has a unique example Event type that serializes to a non-empty payload.
	events := map[string]string{}
	for _, point := range Points() {
		event, ok := Exemplar(point)
		if !ok {
			t.Errorf("point %s is missing an example event", point)
			continue
		}
		if event.Point() != point {
			t.Errorf("the example for point %s is an event for point %s", point, event.Point())
		}
		if payload, ok := Example(point); !ok || len(payload) == 0 {
			t.Errorf("example for point %s failed to serialize to a non-empty payload", point)
		}
		kind := reflect.TypeOf(event).Name()
		if other, taken := events[kind]; taken {
			t.Errorf("points %s and %s share event type %s", other, point, kind)
		}
		events[kind] = point
	}
	for point := range declared() {
		if _, known := points()[point]; !known {
			t.Errorf("an example is declared for %s, which is not a hook point", point)
		}
	}
	// Verify every point is fired by at least one package that constructs its event, declares a Site, and has its Fires registered.
	found := readSources(t, names, events)
	for _, point := range Points() {
		fired := false
		for dir, built := range found.built {
			fired = fired || built[point] && found.sited[dir][point]
		}
		if !fired {
			t.Errorf("no package fires %s: missing both event construction and hooks.Site declaration", point)
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(found.sited)) {
		for _, point := range slices.Sorted(maps.Keys(found.sited[dir])) {
			if !found.built[dir][point] {
				t.Errorf("%s declares a hooks.Site for %s but does not build its event", dir, point)
			}
		}
		if !found.read[modulePath+"/"+dir] {
			t.Errorf("%s declares hook sites that are never registered via Fires", dir)
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(found.built)) {
		for _, point := range slices.Sorted(maps.Keys(found.built[dir])) {
			if !found.sited[dir][point] {
				t.Errorf("%s builds an event for %s but does not declare its hooks.Site", dir, point)
			}
		}
	}
}

// answering is a test Registrant returning fixed hook callbacks.
type answering []Hook

func (a answering) Hooks(*config.Config) []Hook { return a }

// answered creates an isolated test Hooks host and Config with mock callbacks returning results.
func answered(t *testing.T, point string, results ...*Result) (*Hooks, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	h := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	var set answering
	for i, result := range results {
		set = append(set, Hook{Point: point, Name: point + ":" + strconv.Itoa(i), Run: func(context.Context, Event) (*Result, error) {
			return result, nil
		}})
	}
	h.Register(set)
	return h, cfg
}

func TestTheFirstDecisiveAnswerDecidesAMessageOfAChatApp(t *testing.T) {
	message := Arriving{Platform: "telegram", Text: "hello", Message: "1"}
	for name, c := range map[string]struct {
		results []*Result
		want    Dispatched
	}{
		"no hook":              {nil, Dispatched{}},
		"skip":                 {[]*Result{{Action: Skip, Message: " spam "}}, Dispatched{Skip: true, Reason: "spam"}},
		"rewrite":              {[]*Result{{Action: Rewrite, Set: map[string]string{"text": "hi"}}}, Dispatched{Text: "hi", Rewritten: true}},
		"allow before skip":    {[]*Result{{Action: Allow}, {Action: Skip}}, Dispatched{}},
		"skip before rewrite":  {[]*Result{{Action: Skip}, {Action: Rewrite, Set: map[string]string{"text": "hi"}}}, Dispatched{Skip: true}},
		"rewrite without text": {[]*Result{{Action: Rewrite}, {Action: Skip, Message: "late"}}, Dispatched{Skip: true, Reason: "late"}},
		"nothing decisive":     {[]*Result{nil, {Context: "more"}}, Dispatched{}},
	} {
		h, cfg := answered(t, PreGatewayDispatch, c.results...)
		if got := h.PreDispatch(t.Context(), cfg, message); got != c.want {
			t.Errorf("%s: PreDispatch returned %+v, want %+v", name, got, c.want)
		}
	}
}

func TestAHookTakesOverAMessageLetIn(t *testing.T) {
	message := Admitted{SessionKey: "agent:main:telegram:dm:1", Session: "s", Platform: "telegram", Message: "1", Text: "hello"}
	for name, c := range map[string]struct {
		results []*Result
		want    Consumed
	}{
		"no hook":            {nil, Consumed{}},
		"handled with reply": {[]*Result{{Action: Handled, Message: " done "}}, Consumed{Handled: true, Reply: "done"}},
		"handled silently":   {[]*Result{{Context: "more"}, {Action: Handled}}, Consumed{Handled: true}},
		"passed to session":  {[]*Result{{Action: Allow}, {Action: Skip}}, Consumed{}},
	} {
		h, cfg := answered(t, PostGatewayAdmission, c.results...)
		if got := h.PostAdmission(t.Context(), cfg, message); got != c.want {
			t.Errorf("%s: PostAdmission returned %+v, want %+v", name, got, c.want)
		}
	}
}

func TestTheSitesOfAPointAreThoseItsFirersDeclare(t *testing.T) {
	h, _ := answered(t, AgentLoopStopped)
	if fired := h.Fired(AgentLoopStopped); len(fired) != 0 {
		t.Fatalf("expected no firing sites for %s, got %v", AgentLoopStopped, fired)
	}
	nested := &Registry{}
	nested.Register(Sites{{Point: AgentLoopStopped, By: "the agent", When: "when a reply stops"}, {Point: PreCommand, By: "the agent"}})
	h.Register(nested)
	h.Register(Sites{{Point: AgentLoopStopped, By: "a plugin", When: "when a plugin reply stops"}})
	fired := h.Fired(AgentLoopStopped)
	if len(fired) != 2 || fired[0].By != "the agent" || fired[1].By != "a plugin" {
		t.Errorf("unexpected firing sites: %+v", fired)
	}
	if nested.Host() != h {
		t.Error("nested registry Host() did not return parent host")
	}
	// Verify every known stop cause maps to a distinct description.
	for cause, reason := range stopReasons() {
		if reason == "" || reason == cause || StopReason(cause) != reason {
			t.Errorf("StopReason(%q) = %q, want %q", cause, StopReason(cause), reason)
		}
	}
	if StopReason("something else") != "something else" {
		t.Error("unknown stop cause was not returned unchanged")
	}
}
