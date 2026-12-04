//go:build !android

package heic

import (
	"bytes"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	library "github.com/gen2brain/heic"
)

// The files this package is on Android, each by the file of the library it is a copy of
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

// Folder of the library as this test was built with it: where the compiler read the file that holds Decode, which a build with
// -trimpath names below the module cache
func libraryFolder(t *testing.T) string {
	t.Helper()
	pc := reflect.ValueOf(library.Decode).Pointer()
	file, _ := runtime.FuncForPC(pc).FileLine(pc)
	if file == "" {
		t.Fatal("the file of the library's Decode is not known")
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
		t.Fatalf("the library is not at %s: %v", folder, err)
	}
	return folder
}

// A Go file of the library as its copy holds it: without its //go:build and //go:generate lines and the empty line after each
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

// A build of Android as the go command reads the files of a folder for it: by their names and their //go:build lines
func android(arch string) build.Context {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = "android", arch, true, []string{"goolm"}
	return ctx
}

// The copies are the files of the version of the library go.mod requires, so a new version of the library is a new version on Android too
func TestTheCopiesAreTheLibrarysFiles(t *testing.T) {
	folder := libraryFolder(t)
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
		// A Go copy is the library's code. Its comments are free to differ
		if strings.HasSuffix(of, ".go") {
			want, got = code(t, of, copied(want)), code(t, name, got)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is not %s of the library at %s. Copy it again, without its //go:build and //go:generate lines.", name, of, folder)
		}
	}
}

// The files the copies are of are every file the library builds for Android on arm, the build of Android that compiles: a file the
// library adds to that build is one more to copy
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
			t.Errorf("the library builds %s for Android on arm: %v, and this package holds a copy of it: %v", name, built, of[name])
		}
	}
}

// The reason for the copies stands: the library still builds its reader through libheif and the stand-in for it together for Android
// on arm64. Once it does not, this package is the library on Android too, and the copies and this test go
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
		t.Errorf("the library at %s no longer builds decode_dynamic.go and purego_other.go together for android on arm64, so it compiles "+
			"there: import it on Android too, and delete the copies (*_android.go, lib, LICENSE) and this test", folder)
	}
}
