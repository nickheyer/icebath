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

// The module every import path of the tree starts with
const testModule = "github.com/nickheyer/icebath/v2"

// The packages under the sessions host that a file of package room may import: the authority contract and the error family, which hold
// no store and call none
var testContracts = []string{testModule + "/internal/sessions/authority", testModule + "/internal/sessions/fault"}

// The files of package room that may open a transaction on the rooms file: the store's own write, read and preparation, and the member
// guard, which runs its check inside the transaction it holds
var testOpeners = []string{"store.go", "guard.go"}

// No file of package room but its tests reaches the session store, so no rooms write transaction can call it, and a member guard that
// holds the session store writer and then the rooms store writer takes them in an order that has no way back (ruling 3.3). The files
// import neither the sessions host nor the sessions plugin, and only the store and the member guard open a transaction on the rooms
// file
func TestNoRoomsWriteReachesTheSessionStore(t *testing.T) {
	names, err := filepath.Glob("*.go")
	testOK(t, "listing the files of package room", err)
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
			testOK(t, "reading an import of "+name, err)
			host := path == testModule+"/internal/sessions" || strings.HasPrefix(path, testModule+"/internal/sessions/") &&
				!slices.Contains(testContracts, path)
			if host || strings.HasPrefix(path, testModule+"/internal/plugins/defaults/sessions/") {
				t.Errorf("%s imports %s, so a rooms write could reach the session store", name, path)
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
				t.Errorf("%s opens a transaction at %s, which only the store and the member guard may do", name, files.Position(call.Pos()))
			case "Exec", "ExecContext":
				for _, arg := range call.Args {
					if text, ok := arg.(*ast.BasicLit); ok && text.Kind == token.STRING && strings.HasPrefix(strings.ToUpper(strings.Trim(
						text.Value, "`\" \n")), "BEGIN") {
						t.Errorf("%s begins a transaction at %s, which only the store and the member guard may do", name,
							files.Position(call.Pos()))
					}
				}
			}
			return true
		})
	}
	if read == 0 {
		t.Fatal("no file of package room was read")
	}
	for _, name := range testOpeners {
		testTrue(t, "the package has the file "+name, slices.Contains(names, name))
	}
}
