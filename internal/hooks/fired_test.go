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

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Import paths of the module and of the hooks host, as the files of the tree import them
const (
	modulePath = "github.com/nickheyer/icebath/v2"
	hostPath   = modulePath + "/internal/hooks"
)

// What the source of the tree says of the points, by the folder of each package: the points it builds an event of inside a function, the
// points it declares a site of, and the packages whose Fires something reads
type sources struct {
	built, sited map[string]map[string]bool
	read         map[string]bool
}

// The constants of the host that name a point, by their names, read from its own source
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
					if _, known := points[text]; known {
						names[name.Name] = text
					}
				}
			}
		}
	}
	return names
}

// Reads every file of the tree that is no test and not generated and imports the host, by its syntax alone: each composite literal of an
// event type of the host inside a function, each hooks.Site with the point it names, and each Fires of a package something reads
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
			// Packages the file imports, by the name it calls each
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
			// Name an expression takes from the host, such as Site of hooks.Site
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
						t.Errorf("%s declares a site of a point it does not name by a constant of the hooks", fset.Position(pair.Pos()))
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
	if len(names) != len(points) {
		t.Fatalf("the source of the host names %d points by a constant, and it declares %d", len(names), len(points))
	}
	// Every point is declared with an example of an event type of its own, which writes as a payload
	events := map[string]string{}
	for _, point := range Points() {
		event, ok := Exemplar(point)
		if !ok {
			t.Errorf("the point %s has no example of its event", point)
			continue
		}
		if event.Point() != point {
			t.Errorf("the example for point %s is an event for point %s", point, event.Point())
		}
		if payload, ok := Example(point); !ok || len(payload) == 0 {
			t.Errorf("the example of the point %s does not write as a payload", point)
		}
		kind := reflect.TypeOf(event).Name()
		if other, taken := events[kind]; taken {
			t.Errorf("the points %s and %s share the event type %s", other, point, kind)
		}
		events[kind] = point
	}
	for point := range declared {
		if _, known := points[point]; !known {
			t.Errorf("an example is declared for %s, which is not a hook point", point)
		}
	}
	// Every point is fired: some package builds its event inside a function and declares a site of it, which something registers
	found := readSources(t, names, events)
	for _, point := range Points() {
		fired := false
		for dir, built := range found.built {
			fired = fired || built[point] && found.sited[dir][point]
		}
		if !fired {
			t.Errorf("nothing fires %s: no package builds its event inside a function and declares a hooks.Site of it", point)
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(found.sited)) {
		for _, point := range slices.Sorted(maps.Keys(found.sited[dir])) {
			if !found.built[dir][point] {
				t.Errorf("%s declares a hooks.Site for %s but does not build its event", dir, point)
			}
		}
		if !found.read[modulePath+"/"+dir] {
			t.Errorf("%s declares sites nothing registers: nothing reads its Fires", dir)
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

// Hooks of the test's own, each answering a point with a result
type answering []Hook

func (a answering) Hooks(*config.Config) []Hook { return a }

// A host of a profile of the test's own with the hooks given set, each named for its place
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
		"no hook":                 {nil, Dispatched{}},
		"skip":                    {[]*Result{{Action: Skip, Message: " spam "}}, Dispatched{Skip: true, Reason: "spam"}},
		"rewrite":                 {[]*Result{{Action: Rewrite, Set: map[string]string{"text": "hi"}}}, Dispatched{Text: "hi", Rewritten: true}},
		"allow before skip":       {[]*Result{{Action: Allow}, {Action: Skip}}, Dispatched{}},
		"skip before rewrite":     {[]*Result{{Action: Skip}, {Action: Rewrite, Set: map[string]string{"text": "hi"}}}, Dispatched{Skip: true}},
		"a rewrite with no words": {[]*Result{{Action: Rewrite}, {Action: Skip, Message: "late"}}, Dispatched{Skip: true, Reason: "late"}},
		"nothing decisive":        {[]*Result{nil, {Context: "more"}}, Dispatched{}},
	} {
		h, cfg := answered(t, PreGatewayDispatch, c.results...)
		if got := h.PreDispatch(t.Context(), cfg, message); got != c.want {
			t.Errorf("%s: the hooks made %+v of the message, not %+v", name, got, c.want)
		}
	}
}

func TestAHookTakesOverAMessageLetIn(t *testing.T) {
	message := Admitted{SessionKey: "agent:main:telegram:dm:1", Session: "s", Platform: "telegram", Message: "1", Text: "hello"}
	for name, c := range map[string]struct {
		results []*Result
		want    Consumed
	}{
		"no hook":             {nil, Consumed{}},
		"handled with words":  {[]*Result{{Action: Handled, Message: " done "}}, Consumed{Handled: true, Reply: "done"}},
		"handled silently":    {[]*Result{{Context: "more"}, {Action: Handled}}, Consumed{Handled: true}},
		"left to the session": {[]*Result{{Action: Allow}, {Action: Skip}}, Consumed{}},
	} {
		h, cfg := answered(t, PostGatewayAdmission, c.results...)
		if got := h.PostAdmission(t.Context(), cfg, message); got != c.want {
			t.Errorf("%s: the hooks made %+v of the message, not %+v", name, got, c.want)
		}
	}
}

func TestTheSitesOfAPointAreThoseItsFirersDeclare(t *testing.T) {
	h, _ := answered(t, AgentLoopStopped)
	if fired := h.Fired(AgentLoopStopped); len(fired) != 0 {
		t.Fatalf("a point nothing declared a site of is fired from %v", fired)
	}
	nested := &Registry{}
	nested.Register(Sites{{Point: AgentLoopStopped, By: "the agent", When: "as a reply is stopped"}, {Point: PreCommand, By: "the agent"}})
	h.Register(nested)
	h.Register(Sites{{Point: AgentLoopStopped, By: "a plugin", When: "as its own reply is stopped"}})
	fired := h.Fired(AgentLoopStopped)
	if len(fired) != 2 || fired[0].By != "the agent" || fired[1].By != "a plugin" {
		t.Errorf("the point is fired from %+v", fired)
	}
	if nested.Host() != h {
		t.Error("a registry nested in the host does not reach it")
	}
	// Every cause a reply is stopped for is told in words of its own
	for cause, reason := range stopReasons {
		if reason == "" || reason == cause || StopReason(cause) != reason {
			t.Errorf("the cause %s is told as %q", cause, StopReason(cause))
		}
	}
	if StopReason("something else") != "something else" {
		t.Error("a cause icebath does not know is not told as itself")
	}
}
