//go:build !android

package heic

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	library "github.com/gen2brain/heic"
)

// copies maps local *_android.go vendored files to their upstream paths in github.com/gen2brain/heic.
var copies = map[string]string{
	"heic_android.go":          "heic.go",
	"isobmff_android.go":       "isobmff.go",
	"exif_android.go":          "exif.go",
	"sequence_android.go":      "sequence.go",
	"decode_wazero_android.go": "decode_wazero.go",
	"purego_other_android.go":  "purego_other.go",
	"lib/heic.wasm.gz":         "lib/heic.wasm.gz",
	"LICENSE":                  "LICENSE",
}

// hardenedCopies lists vendored *_android.go files carrying local bounds and allocation hardening on top of upstream gen2brain/heic.
var hardenedCopies = map[string]bool{
	"isobmff_android.go":  true,
	"exif_android.go":     true,
	"sequence_android.go": true,
}

// libraryFolder locates the gen2brain/heic module directory used to build this test.
func libraryFolder(t *testing.T) string {
	t.Helper()
	pc := reflect.ValueOf(library.Decode).Pointer()
	file, _ := runtime.FuncForPC(pc).FileLine(pc)
	if file == "" {
		t.Fatal("cannot locate gen2brain/heic source file for Decode")
	}
	if !filepath.IsAbs(file) {
		cache := os.Getenv("GOMODCACHE")
		if cache == "" {
			if list := filepath.SplitList(build.Default.GOPATH); len(list) > 0 && list[0] != "" {
				cache = filepath.Join(list[0], "pkg", "mod")
			}
		}
		file = filepath.Join(cache, filepath.FromSlash(file))
	}
	folder := filepath.Dir(file)
	if _, err := os.Stat(filepath.Join(folder, "heic.go")); err != nil {
		t.Fatalf("gen2brain/heic directory not found at %s: %v", folder, err)
	}
	return folder
}

// copied strips //go:build and //go:generate directives (and trailing blank lines) from an upstream Go file.
func copied(source []byte) []byte {
	lines := strings.Split(string(source), "\n")
	kept := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "//go:build ") || strings.HasPrefix(lines[i], "//go:generate ") {
			if i+1 < len(lines) && lines[i+1] == "" {
				i++
			}
			continue
		}
		kept = append(kept, lines[i])
	}
	return []byte(strings.Join(kept, "\n"))
}

// code returns a Go file printed without its comments, so a copy is compared by its code.
func code(t *testing.T, name string, source []byte) []byte {
	t.Helper()
	files := token.NewFileSet()
	parsed, err := parser.ParseFile(files, name, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var out bytes.Buffer
	if err := printer.Fprint(&out, files, parsed); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out.Bytes()
}

// android returns a build.Context configured for Android on arch.
func android(arch string) build.Context {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = "android", arch, true, []string{"goolm"}
	return ctx
}

// TestTheCopiesAreTheLibrarysFiles verifies unpatched vendored *_android.go files match gen2brain/heic in go.mod
// and type-checks the complete Android package including locally hardened parsers.
func TestTheCopiesAreTheLibrarysFiles(t *testing.T) {
	folder := libraryFolder(t)
	fset := token.NewFileSet()
	var parsedFiles []*ast.File
	for name, of := range copies {
		want, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(of)))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, err := os.ReadFile(filepath.FromSlash(name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.HasSuffix(of, ".go") {
			f, err := parser.ParseFile(fset, name, got, 0)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if name != "decode_wazero_android.go" {
				parsedFiles = append(parsedFiles, f)
			}
			// Comments in vendored Go files may differ from upstream.
			want, got = code(t, of, copied(want)), code(t, name, got)
			if hardenedCopies[name] {
				if bytes.Equal(got, want) {
					t.Errorf("%s no longer differs from upstream %s; update hardenedCopies", name, of)
				}
				continue
			}
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from %s at %s; re-copy it without //go:build and //go:generate lines", name, of, folder)
		}
	}
	stub, err := parser.ParseFile(fset, "wazero_stub.go", `package heic
import ("image"; "io")
func decodeSequence([]byte) ([][]byte, int, int, error) { return nil, 0, 0, nil }
func decode(io.Reader, bool) (image.Image, image.Config, error) { return nil, image.Config{}, nil }
func initialize() {}
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	parsedFiles = append(parsedFiles, stub)
	conf := types.Config{Importer: importer.Default()}
	if _, err := conf.Check("github.com/nickheyer/icebath/v2/internal/heic", fset, parsedFiles, nil); err != nil {
		t.Fatalf("android vendored package failed type-check: %v", err)
	}
}

// TestTheCopiesAreAllTheLibraryBuildsWithoutLibheif verifies copies covers every file gen2brain/heic builds for Android arm.
func TestTheCopiesAreAllTheLibraryBuildsWithoutLibheif(t *testing.T) {
	folder := libraryFolder(t)
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	of := map[string]bool{}
	for _, name := range copies {
		of[name] = true
	}
	ctx := android("arm")
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		built, err := ctx.MatchFile(folder, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if built != of[name] {
			t.Errorf("upstream android/arm build mismatch for %s: built=%v, vendored=%v", name, built, of[name])
		}
	}
}

// TestTheLibraryDoesNotBuildForAndroid fails if upstream gen2brain/heic fixes Android arm64 compilation, signaling the vendored *_android.go copies can be removed.
func TestTheLibraryDoesNotBuildForAndroid(t *testing.T) {
	folder := libraryFolder(t)
	ctx := android("arm64")
	both := true
	for _, name := range []string{"decode_dynamic.go", "purego_other.go"} {
		built, err := ctx.MatchFile(folder, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		both = both && built
	}
	if !both {
		t.Errorf("gen2brain/heic at %s now compiles without conflicts on android/arm64; remove vendored *_android.go copies, lib, LICENSE, and this test, and delegate on Android too", folder)
	}
}
