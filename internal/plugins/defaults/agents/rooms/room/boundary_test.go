package room

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// testModule is the repository Go module prefix.
const testModule = "github.com/lotekrelay/icebath/v2"

// testContracts lists the session contract packages that package room may import without creating a store dependency.
var testContracts = []string{testModule + "/internal/sessions/authority", testModule + "/internal/sessions/fault"}

// testOpeners lists the package room files permitted to open database transactions.
var testOpeners = []string{"store.go", "guard.go"}

// TestNoRoomsWriteReachesTheSessionStore verifies that non-test files in package room never import the session store or plugin, and only
// store.go and guard.go open database transactions, preventing lock inversion with MemberGuard.
func TestNoRoomsWriteReachesTheSessionStore(t *testing.T) {
	names, err := filepath.Glob("*.go")
	testOK(t, "listing package room files", err)
	files := token.NewFileSet()
	read := 0
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(files, name, nil, parser.SkipObjectResolution)
		testOK(t, "parsing "+name, err)
		if parsed.Name.Name != "room" {
			continue
		}
		read++
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			testOK(t, "reading import in "+name, err)
			host := path == testModule+"/internal/sessions" || strings.HasPrefix(path, testModule+"/internal/sessions/") &&
				!slices.Contains(testContracts, path)
			if host || strings.HasPrefix(path, testModule+"/internal/plugins/defaults/sessions/") {
				t.Errorf("%s imports %s, which could reach the session store from a room write", name, path)
			}
		}
		if slices.Contains(testOpeners, name) {
			continue
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			picked, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch picked.Sel.Name {
			case "Begin", "BeginTx":
				t.Errorf("%s opens a transaction at %s; only store.go and guard.go may do so", name, files.Position(call.Pos()))
			case "Exec", "ExecContext":
				for _, arg := range call.Args {
					if text, ok := arg.(*ast.BasicLit); ok && text.Kind == token.STRING && strings.HasPrefix(strings.ToUpper(strings.Trim(
						text.Value, "`\" \n")), "BEGIN") {
						t.Errorf("%s begins a transaction at %s; only store.go and guard.go may do so", name,
							files.Position(call.Pos()))
					}
				}
			}
			return true
		})
	}
	if read == 0 {
		t.Fatal("no package room files were parsed")
	}
	for _, name := range testOpeners {
		testTrue(t, "package includes "+name, slices.Contains(names, name))
	}
}
