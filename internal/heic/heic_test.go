//go:build !android && !(windows && 386)

package heic

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"image"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	library "github.com/gen2brain/heic"
)

// copies lists the upstream files copied from github.com/gen2brain/heic.
var copies = []string{
	"decode_dynamic.go",
	"decode_dynamic_other.go",
	"decode_dynamic_windows.go",
	"exif.go",
	"heic.go",
	"isobmff.go",
	"purego_darwin.go",
	"purego_other.go",
	"purego_unix.go",
	"purego_windows.go",
	"sequence.go",
	"LICENSE",
}

// notCopied lists the files of github.com/gen2brain/heic omitted here: the WASM decoder and wasm2go output,
// which are built from the AGPL-3.0-only heic crate and replaced by the pure-Go decoder in internal/heic/heif.
var notCopied = []string{
	"decode_wasm2go.go",
	"decode_wazero.go",
	"libheic.go",
	"lib/heic.wasm.gz",
}

// own lists the Go files in this package that are not copied from upstream.
var own = []string{"decode_pure.go"}

// hardenedCopies lists the copied files modified from upstream: bounds checks in the ISOBMFF, sequence, and Exif
// parsers, empty-input and sequence-memory checks in the libheif binding, non-panicking ELF detection on Linux,
// and pure-Go fallback in place of WASM.
var hardenedCopies = map[string]bool{
	"decode_dynamic.go": true,
	"exif.go":           true,
	"heic.go":           true,
	"isobmff.go":        true,
	"purego_other.go":   true,
	"purego_unix.go":    true,
	"sequence.go":       true,
}

// targets lists the GOOS/GOARCH pairs verified by TestTheCopiesBuildEverywhere.
var targets = [][2]string{
	{"linux", "amd64"}, {"linux", "arm64"}, {"linux", "386"}, {"linux", "arm"}, {"linux", "riscv64"}, {"linux", "loong64"},
	{"linux", "mips"}, {"linux", "ppc64le"}, {"darwin", "amd64"}, {"darwin", "arm64"}, {"ios", "arm64"}, {"windows", "amd64"},
	{"windows", "arm64"}, {"windows", "386"}, {"android", "arm64"}, {"android", "amd64"}, {"android", "arm"}, {"android", "386"},
	{"freebsd", "amd64"}, {"netbsd", "amd64"}, {"openbsd", "amd64"},
}

// tagSets lists the build tags checked on every target: the project's goolm alone and with the library's nodynamic tag.
var tagSets = [][]string{{"goolm"}, {"goolm", "nodynamic"}}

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

// sources returns the sorted names of the non-test Go files in dir.
func sources(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// matched returns the sorted non-test Go files of dir that ctx builds.
func matched(t *testing.T, ctx build.Context, dir string) []string {
	t.Helper()
	var names []string
	for _, name := range sources(t, dir) {
		ok, err := ctx.MatchFile(dir, name)
		if err != nil {
			t.Fatalf("%s: %v", filepath.Join(dir, name), err)
		}
		if ok {
			names = append(names, name)
		}
	}
	return names
}

// goFiles returns the Go files among names, sorted.
func goFiles(names ...[]string) []string {
	var out []string
	for _, list := range names {
		for _, name := range list {
			if strings.HasSuffix(name, ".go") {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// unloaded is a stub importer that skips loading packages, so type-checking sees only the given files.
type unloaded struct{}

func (unloaded) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	return nil, errors.New("not loaded")
}

// declarationProblems type-checks files as one package without loading its imports and returns every error that does not come
// from an import it could not load. go/types reports a failed import once and checks nothing it would need that import for, so
// what is left comes from the package's own declarations: a name declared twice, a method declared twice, a field and method
// sharing a name, or a name or member used and declared nowhere.
func declarationProblems(fset *token.FileSet, files []*ast.File) []string {
	var found []string
	conf := types.Config{
		Importer: unloaded{},
		Error: func(err error) {
			var typed types.Error
			if !errors.As(err, &typed) || strings.HasPrefix(typed.Msg, "could not import ") {
				return
			}
			found = append(found, err.Error())
		},
	}
	conf.Check("github.com/lotekrelay/icebath/v2/internal/heic", fset, files, nil)
	return found
}

// TestDeclarationProblemsCatchesMembers verifies the check reports a method declared twice and a member used and declared
// nowhere, the mistakes a wrong file set makes between files that share a type.
func TestDeclarationProblemsCatchesMembers(t *testing.T) {
	fset := token.NewFileSet()
	var files []*ast.File
	for i, source := range []string{
		"package heic\n\ntype t struct{}\n\nfunc (t) m() {}\n",
		"package heic\n\nfunc (t) m() {}\n\nfunc f(x t) { x.n() }\n",
	} {
		f, err := parser.ParseFile(fset, fmt.Sprintf("file%d.go", i), source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	found := strings.Join(declarationProblems(fset, files), "\n")
	if !strings.Contains(found, "already declared") && !strings.Contains(found, "redeclared") {
		t.Errorf("the method declared twice is not reported: %q", found)
	}
	if !strings.Contains(found, "x.n undefined") {
		t.Errorf("the missing member is not reported: %q", found)
	}
}

// TestTheCopiesAreTheLibrarysFiles verifies each copy matches its gen2brain/heic file apart from comments and build constraints,
// that each hardened copy still differs from it, and that no file left out was copied.
func TestTheCopiesAreTheLibrarysFiles(t *testing.T) {
	folder := libraryFolder(t)
	for _, name := range copies {
		want, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(name)))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, err := os.ReadFile(filepath.FromSlash(name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.HasSuffix(name, ".go") {
			want, got = code(t, name, copied(want)), code(t, name, got)
			if hardenedCopies[name] {
				if bytes.Equal(got, want) {
					t.Errorf("%s matches upstream code, drop it from hardenedCopies", name)
				}
				continue
			}
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from %s, copy it again and keep only its build constraint", name, folder)
		}
	}
	for _, name := range notCopied {
		if _, err := os.Stat(filepath.Join(folder, filepath.FromSlash(name))); err != nil {
			t.Errorf("%s is not in %s, drop it from notCopied", name, folder)
		}
		if _, err := os.Stat(filepath.FromSlash(name)); err == nil {
			t.Errorf("%s is built from the AGPL heic crate and must not be in this package", name)
		}
	}
}

// TestTheCopiesAreAllTheLibrarysFiles verifies copies and notCopied cover every gen2brain/heic Go file,
// and copies and own cover every local Go file.
func TestTheCopiesAreAllTheLibrarysFiles(t *testing.T) {
	folder := libraryFolder(t)
	if got, want := sources(t, folder), goFiles(copies, notCopied); !slices.Equal(got, want) {
		t.Errorf("the Go files in %s are %v, copies and notCopied list %v", folder, got, want)
	}
	if got, want := sources(t, "."), goFiles(copies, own); !slices.Equal(got, want) {
		t.Errorf("the Go files here are %v, copies and own list %v", got, want)
	}
}

// TestTheCopiesBuildEverywhere verifies that for every target, tag set, and cgo setting, this package builds
// cleanly without duplicate or missing declarations. It matches upstream's file selection (minus notCopied plus own),
// except on windows/arm64 where dynamic libheif is intentionally excluded because decode_dynamic_windows.go uses
// the x64 MSVC sret out-param convention, and on android/windows-386 where upstream itself has duplicate declarations.
func TestTheCopiesBuildEverywhere(t *testing.T) {
	folder := libraryFolder(t)
	fset := token.NewFileSet()
	parsed := map[string]*ast.File{}
	checked := map[string][]string{}
	problems := func(dir string, names []string) []string {
		key := dir + "|" + strings.Join(names, ",")
		if found, ok := checked[key]; ok {
			return found
		}
		var files []*ast.File
		for _, name := range names {
			path := filepath.Join(dir, name)
			f, ok := parsed[path]
			if !ok {
				var err error
				if f, err = parser.ParseFile(fset, path, nil, parser.SkipObjectResolution); err != nil {
					t.Fatal(err)
				}
				parsed[path] = f
			}
			files = append(files, f)
		}
		found := declarationProblems(fset, files)
		checked[key] = found
		return found
	}

	for _, target := range targets {
		for _, tags := range tagSets {
			for _, cgo := range []bool{false, true} {
				ctx := build.Default
				ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = target[0], target[1], cgo, tags
				config := fmt.Sprintf("%s/%s tags=%s cgo=%v", target[0], target[1], strings.Join(tags, ","), cgo)
				ours, theirs := matched(t, ctx, "."), matched(t, ctx, folder)
				if found := problems(".", ours); len(found) > 0 {
					t.Errorf("%s: the files %v do not build: %s", config, ours, strings.Join(found, "; "))
				}
				if len(problems(folder, theirs)) > 0 {
					if ok, err := ctx.MatchFile(".", "heic_test.go"); err != nil || ok {
						t.Errorf("%s: upstream does not build here, so heic_test.go, which imports it, must not either (%v)", config, err)
					}
					continue
				}
				if target == [2]string{"windows", "arm64"} {
					if !slices.Contains(ours, "purego_other.go") || slices.Contains(ours, "decode_dynamic.go") ||
						slices.Contains(ours, "decode_dynamic_windows.go") || slices.Contains(ours, "purego_windows.go") {
						t.Errorf("%s: windows/arm64 must use purego_other.go instead of dynamic libheif, got %v", config, ours)
					}
					continue
				}
				var want []string
				for _, name := range theirs {
					if !slices.Contains(notCopied, name) {
						want = append(want, name)
					}
				}
				for _, name := range own {
					if ok, err := ctx.MatchFile(".", name); err == nil && ok {
						want = append(want, name)
					}
				}
				slices.Sort(want)
				if !slices.Equal(ours, want) {
					t.Errorf("%s: upstream builds %v and this package builds %v, follow upstream's build constraints", config, theirs, ours)
				}
			}
		}
	}
}

// decoded lists what gen2brain/heic test images decode to in every mode: the size after their transforms, the frames and their
// delay. test.heic is a grid of 512x512 tiles on a 1346x1346 canvas, and test_exif.heic a 640x480 picture its irot turns a quarter.
var decoded = map[string]struct {
	w, h   int
	frames int
	delay  float64
}{
	"test8.heic":     {512, 512, 1, 0},
	"test.heic":      {1346, 1346, 1, 0},
	"test_exif.heic": {480, 640, 1, 0},
	"anim.heic":      {176, 128, 17, 0.08},
}

// TestTheCopiesDecodeAsTheLibraryDoes reads every gen2brain/heic test image with this package and with the library, which is the
// oracle for what its own Go code computes: the size DecodeConfig reports, the frame counts, the delays and DecodeExif, and the
// sizes Decode and DecodeAll return. Its pixels are not compared. Without libheif they came from the heic crate this package no
// longer contains, which decodes the monochrome gray.heic with chroma it does not have and anim.heic, from its first picture with
// two references and a collocated picture with motion, differently from libde265. TestTheGoDecoderMatchesLibheif compares pixels
// with libde265 instead, and the heif package with upstream's reference planes. Each image in decoded must also decode as listed.
func TestTheCopiesDecodeAsTheLibraryDoes(t *testing.T) {
	folder := libraryFolder(t)
	paths, err := filepath.Glob(filepath.Join(folder, "testdata", "*.heic"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no gen2brain/heic test images in %s: %v", folder, err)
	}
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		prev := library.ForceWasmMode
		library.ForceWasmMode = goMode
		t.Cleanup(func() { library.ForceWasmMode = prev })

		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("%s go=%v", filepath.Base(path), goMode)

			cfg, err := DecodeConfig(bytes.NewReader(data))
			theirCfg, theirErr := library.DecodeConfig(bytes.NewReader(data))
			if bothRead(t, name+" DecodeConfig", err, theirErr) && (cfg.Width != theirCfg.Width || cfg.Height != theirCfg.Height) {
				t.Errorf("%s: DecodeConfig = %dx%d, the library %dx%d", name, cfg.Width, cfg.Height, theirCfg.Width, theirCfg.Height)
			}

			img, err := Decode(bytes.NewReader(data))
			theirImg, theirErr := library.Decode(bytes.NewReader(data))
			if bothRead(t, name+" Decode", err, theirErr) {
				if img.ColorModel() != cfg.ColorModel {
					t.Errorf("%s: Decode returns a %T but DecodeConfig reports another color model", name, img)
				}
				if b := img.Bounds(); b != theirImg.Bounds() || b.Dx() != cfg.Width || b.Dy() != cfg.Height {
					t.Errorf("%s: Decode = %v, the library %v, DecodeConfig %dx%d", name, b, theirImg.Bounds(), cfg.Width, cfg.Height)
				}
			}

			all, err := DecodeAll(bytes.NewReader(data))
			theirAll, theirErr := library.DecodeAll(bytes.NewReader(data))
			if bothRead(t, name+" DecodeAll", err, theirErr) {
				if len(all.Image) != len(theirAll.Image) || len(all.Delay) != len(theirAll.Delay) {
					t.Errorf("%s: DecodeAll = %d frames, the library %d", name, len(all.Image), len(theirAll.Image))
				} else {
					for i := range all.Image {
						if all.Image[i].Bounds() != theirAll.Image[i].Bounds() {
							t.Errorf("%s: frame %d is %v, the library's %v", name, i, all.Image[i].Bounds(), theirAll.Image[i].Bounds())
						}
						if math.Abs(all.Delay[i]-theirAll.Delay[i]) > 1e-9 {
							t.Errorf("%s: frame %d lasts %v, the library says %v", name, i, all.Delay[i], theirAll.Delay[i])
						}
					}
				}
			}

			if want, ok := decoded[filepath.Base(path)]; ok {
				if cfg.Width != want.w || cfg.Height != want.h {
					t.Errorf("%s: DecodeConfig = %dx%d, want %dx%d", name, cfg.Width, cfg.Height, want.w, want.h)
				}
				if img == nil || img.Bounds() != image.Rect(0, 0, want.w, want.h) {
					t.Errorf("%s: Decode does not give %dx%d", name, want.w, want.h)
				}
				if all == nil || len(all.Image) != want.frames {
					t.Errorf("%s: DecodeAll does not give %d frames", name, want.frames)
				} else {
					for i, d := range all.Delay {
						if all.Image[i].Bounds() != image.Rect(0, 0, want.w, want.h) || math.Abs(d-want.delay) > 1e-9 {
							t.Errorf("%s: frame %d is %v for %vs, want %dx%d for %vs", name, i, all.Image[i].Bounds(), d, want.w, want.h,
								want.delay)
						}
					}
				}
			}

			exif, err := DecodeExif(bytes.NewReader(data))
			theirExif, theirErr := library.DecodeExif(bytes.NewReader(data))
			if err == nil && theirErr == nil {
				ours, theirs := reflect.ValueOf(*exif), reflect.ValueOf(*theirExif)
				for i := range ours.NumField() {
					field := ours.Type().Field(i).Name
					agree(t, name+" DecodeExif "+field, ours.Field(i).Interface(), nil, theirs.FieldByName(field).Interface(), nil)
				}
			} else {
				agree(t, name+" DecodeExif", nil, err, nil, theirErr)
			}
		}
	}
}

// bothRead reports whether both decoders read the file, and reports a failure when only one of them did.
func bothRead(t *testing.T, name string, err, theirErr error) bool {
	t.Helper()
	if (err == nil) != (theirErr == nil) {
		t.Errorf("%s: this package returns error %v, the library %v", name, err, theirErr)
	}
	return err == nil && theirErr == nil
}

// agree reports when this package and the library returned different values or failed differently.
func agree(t *testing.T, name string, ours any, err error, theirs any, theirErr error) {
	t.Helper()
	switch {
	case (err == nil) != (theirErr == nil):
		t.Errorf("%s: this package returns error %v, the library %v", name, err, theirErr)
	case err != nil && err.Error() != theirErr.Error():
		t.Errorf("%s: this package fails with %q, the library with %q", name, err, theirErr)
	case err == nil && !reflect.DeepEqual(ours, theirs):
		t.Errorf("%s: this package and the library return different values", name)
	}
}

// testImage returns a gen2brain/heic test image.
func testImage(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(libraryFolder(t), "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// boxAfter returns the payload for the first typ box after mark first appears in data.
func boxAfter(t *testing.T, data []byte, mark, typ string) []byte {
	t.Helper()
	from := bytes.Index(data, []byte(mark))
	at := bytes.Index(data[max(from, 0):], []byte(typ))
	if from < 0 || at < 4 {
		t.Fatalf("no %s box after %q", typ, mark)
	}
	at += from
	size := int(binary.BigEndian.Uint32(data[at-4:]))
	if size < 8 || at-4+size > len(data) {
		t.Fatalf("the %s box has size %d", typ, size)
	}
	return data[at+4 : at-4+size]
}

// rebuildHvcC returns config, an hvcC payload, with each NAL unit replaced by what swap returns for it.
func rebuildHvcC(t *testing.T, config []byte, swap func(nal []byte) []byte) []byte {
	t.Helper()
	out := append([]byte(nil), config[:23]...)
	rest := config[23:]
	for range int(config[22]) {
		if len(rest) < 3 {
			t.Fatal("the hvcC array header is cut short")
		}
		n := int(binary.BigEndian.Uint16(rest[1:]))
		out = append(out, rest[:3]...)
		rest = rest[3:]
		for range n {
			size := int(binary.BigEndian.Uint16(rest))
			nal := swap(rest[2 : 2+size])
			out = append(out, be16(uint16(len(nal)))...)
			out = append(out, nal...)
			rest = rest[2+size:]
		}
	}
	return out
}

// rbspBits reads an RBSP most significant bit first.
type rbspBits struct {
	b []byte
	i int
}

func (r *rbspBits) bit() byte {
	v := r.b[r.i/8] >> (7 - r.i%8) & 1
	r.i++
	return v
}

func (r *rbspBits) ue() uint32 {
	zeros := 0
	for r.bit() == 0 {
		zeros++
	}
	v := uint32(1)<<zeros - 1
	for i := zeros - 1; i >= 0; i-- {
		v += uint32(r.bit()) << i
	}
	return v
}

// rbspWriter writes an RBSP most significant bit first.
type rbspWriter struct {
	b []byte
	n int
}

func (w *rbspWriter) bit(v byte) {
	if w.n%8 == 0 {
		w.b = append(w.b, 0)
	}
	w.b[len(w.b)-1] |= v << (7 - w.n%8)
	w.n++
}

func (w *rbspWriter) ue(v uint32) {
	v++
	n := 0
	for v>>n > 1 {
		n++
	}
	for range n {
		w.bit(0)
	}
	for i := n; i >= 0; i-- {
		w.bit(byte(v>>i) & 1)
	}
}

// unescaped removes the emulation prevention bytes of a NAL unit payload, and escaped puts them back.
func unescaped(b []byte) []byte {
	var out []byte
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func escaped(b []byte) []byte {
	var out []byte
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// resized returns an SPS NAL unit that declares a w by h picture and otherwise says what sps says. It copies the bits before
// pic_width_in_luma_samples and after pic_height_in_luma_samples, including profile_tier_level for every sub-layer.
func resized(sps []byte, w, h uint32) []byte {
	r := &rbspBits{b: unescaped(sps[2:])}
	out := &rbspWriter{}
	copyBits := func(n int) {
		for range n {
			out.bit(r.bit())
		}
	}
	copyBits(4)
	sub := 0
	for range 3 {
		b := r.bit()
		out.bit(b)
		sub = sub<<1 | int(b)
	}
	copyBits(1 + 88 + 8)
	var profile, level []bool
	for range sub {
		p, l := r.bit(), r.bit()
		out.bit(p)
		out.bit(l)
		profile, level = append(profile, p == 1), append(level, l == 1)
	}
	if sub > 0 {
		copyBits(2 * (8 - sub))
	}
	for i := range sub {
		if profile[i] {
			copyBits(88)
		}
		if level[i] {
			copyBits(8)
		}
	}
	out.ue(r.ue())
	chroma := r.ue()
	out.ue(chroma)
	if chroma == 3 {
		copyBits(1)
	}
	r.ue()
	r.ue()
	out.ue(w)
	out.ue(h)
	stop := len(r.b)*8 - 1
	for r.b[stop/8]>>(7-stop%8)&1 == 0 {
		stop--
	}
	copyBits(stop - r.i)
	out.bit(1)
	return append(append([]byte(nil), sps[:2]...), escaped(out.b)...)
}

// singleSampleSequence builds an msf1 HEIC with one visual track (craftWidth x craftHeight), hvcC config, and one sample.
func singleSampleSequence(config, sample []byte) []byte {
	return sequenceWith(sample, func(at uint32) [][]byte {
		return [][]byte{visualTrack(
			sampleDescription(config),
			isoFull("stsz", 0, be32(0), be32(1), be32(uint32(len(sample)))),
			isoFull("stco", 0, be32(1), be32(at)),
			isoFull("stsc", 0, be32(1), be32(1), be32(1), be32(1)),
			isoFull("stts", 0, be32(1), be32(1), be32(1000)),
		)}
	})
}

// TestCodedFramesLargerThanDeclaredAreRefused checks that the Go decoder rejects coded frames larger than declared
// before allocating pixel buffers: test8.heic with a 16x16 ispe, anim.heic frame 0 under a 64x48 sample entry,
// and the same frame with its SPS widened to 16384x16384.
func TestCodedFramesLargerThanDeclaredAreRefused(t *testing.T) {
	still := bytes.Clone(testImage(t, "test8.heic"))
	at := bytes.Index(still, []byte("ispe"))
	if at < 0 {
		t.Fatal("test8.heic has no ispe")
	}
	copy(still[at+8:], append(be32(16), be32(16)...))

	anim := testImage(t, "anim.heic")
	info, ok := parseSequence(anim)
	if !ok {
		t.Fatal("anim.heic does not parse as a sequence")
	}
	first := anim[info.samples[0].offset : info.samples[0].offset+info.samples[0].size]
	config := boxAfter(t, anim, "pict", "hvcC")
	widened := rebuildHvcC(t, config, func(nal []byte) []byte {
		if nal[0]>>1&0x3f == 33 {
			return resized(nal, 16384, 16384)
		}
		return nal
	})

	files := []struct {
		name string
		file []byte
	}{
		{"still under a smaller ispe", still},
		{"frame under a smaller sample entry", singleSampleSequence(config, first)},
		{"frame with 16384x16384 SPS", singleSampleSequence(widened, first)},
	}
	useDecoder(t, true)
	for _, f := range files {
		for _, r := range []struct {
			name string
			read func(io.Reader) error
		}{
			{"Decode", func(r io.Reader) error { _, err := Decode(r); return err }},
			{"DecodeAll", func(r io.Reader) error { _, err := DecodeAll(r); return err }},
		} {
			var err error
			if n := allocated(func() { err = r.read(bytes.NewReader(f.file)) }); n > allocLimit {
				t.Errorf("%s: %s allocated %d bytes, limit %d", f.name, r.name, n, allocLimit)
			}
			if err == nil {
				t.Errorf("%s: %s decoded a picture larger than the file declares", f.name, r.name)
			}
		}
	}
}

// TestDecodeReadsOneFrameOfASequence decodes the 17-frame anim.heic with Decode and DecodeAll under both decoders.
// Decode must return DecodeAll's first frame while decoding only that frame, allocating a fraction of a full decode.
func TestDecodeReadsOneFrameOfASequence(t *testing.T) {
	data := testImage(t, "anim.heic")
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		DecodeAll(bytes.NewReader(data))
		var img image.Image
		var all *HEIC
		var err, allErr error
		one := allocated(func() { img, err = Decode(bytes.NewReader(data)) })
		every := allocated(func() { all, allErr = DecodeAll(bytes.NewReader(data)) })
		if err != nil || allErr != nil {
			t.Fatalf("go=%v: Decode = %v, DecodeAll = %v", goMode, err, allErr)
		}
		if len(all.Image) != 17 || img.Bounds() != all.Image[0].Bounds() {
			t.Errorf("go=%v: Decode gives %v and DecodeAll %d frames", goMode, img.Bounds(), len(all.Image))
		}
		if one*3 > every {
			t.Errorf("go=%v: Decode allocated %d bytes and DecodeAll %d, so Decode decoded more than the first frame", goMode, one, every)
		}
	}
}

// TestGrayDecodesGray decodes the monochrome gray.heic with the Go decoder. A picture without chroma is gray, so every pixel must
// have equal red, green and blue, which the heic crate's decoder the library used did not give.
func TestGrayDecodesGray(t *testing.T) {
	useDecoder(t, true)
	img, err := Decode(bytes.NewReader(testImage(t, "gray.heic")))
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if r, g, bl, _ := img.At(x, y).RGBA(); r != g || g != bl {
				t.Fatalf("pixel %d,%d is %d,%d,%d, not gray", x, y, r, g, bl)
			}
		}
	}
}

// TestTransformsAreApplied verifies that test_exif.heic (640x480 rotated 90 degrees by irot) is reported and decoded
// as 480x640, and as 640x480 when the rotation angle is cleared.
func TestTransformsAreApplied(t *testing.T) {
	turned := testImage(t, "test_exif.heic")
	at := bytes.Index(turned, []byte("irot"))
	if at < 0 {
		t.Fatal("test_exif.heic has no irot")
	}
	straight := bytes.Clone(turned)
	straight[at+4] = 0
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		for _, c := range []struct {
			name string
			data []byte
			w, h int
		}{{"turned", turned, 480, 640}, {"straight", straight, 640, 480}} {
			want := image.Rect(0, 0, c.w, c.h)
			cfg, err := DecodeConfig(bytes.NewReader(c.data))
			if err != nil || cfg.Width != c.w || cfg.Height != c.h {
				t.Errorf("go=%v %s: DecodeConfig = %dx%d, %v, want %dx%d", goMode, c.name, cfg.Width, cfg.Height, err, c.w, c.h)
			}
			if img, err := Decode(bytes.NewReader(c.data)); err != nil || img.Bounds() != want {
				t.Errorf("go=%v %s: Decode = %v, want %v", goMode, c.name, err, want)
			}
			if all, err := DecodeAll(bytes.NewReader(c.data)); err != nil || len(all.Image) != 1 || all.Image[0].Bounds() != want {
				t.Errorf("go=%v %s: DecodeAll = %v, want one %v frame", goMode, c.name, err, want)
			}
		}
	}
}

// TestLibheifRefusalsFallBackToGo verifies that test8.heic with major brand mif1 still decodes in every mode,
// falling back to the pure-Go decoder when libheif rejects the brand.
func TestLibheifRefusalsFallBackToGo(t *testing.T) {
	data := bytes.Clone(testImage(t, "test8.heic"))
	copy(data[8:12], "mif1")
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		if cfg, err := DecodeConfig(bytes.NewReader(data)); err != nil || cfg.Width != 512 || cfg.Height != 512 {
			t.Errorf("go=%v: DecodeConfig = %dx%d, %v, want 512x512", goMode, cfg.Width, cfg.Height, err)
		}
		if img, err := Decode(bytes.NewReader(data)); err != nil || img.Bounds() != image.Rect(0, 0, 512, 512) {
			t.Errorf("go=%v: Decode = %v, want 512x512", goMode, err)
		}
		if all, err := DecodeAll(bytes.NewReader(data)); err != nil || len(all.Image) != 1 {
			t.Errorf("go=%v: DecodeAll = %v, want one frame", goMode, err)
		}
	}
}

// sizedSequence builds an msf1 HEIC with one w x h visual track, hvcC config, and a single sample.
func sizedSequence(config, sample []byte, w, h uint16) []byte {
	entry := make([]byte, 78)
	binary.BigEndian.PutUint16(entry[6:], 1)
	binary.BigEndian.PutUint16(entry[24:], w)
	binary.BigEndian.PutUint16(entry[26:], h)
	stsd := isoFull("stsd", 0, be32(1), isoBox("hvc1", entry, isoBox("hvcC", config)))
	return sequenceWith(sample, func(at uint32) [][]byte {
		return [][]byte{visualTrack(
			stsd,
			isoFull("stsz", 0, be32(0), be32(1), be32(uint32(len(sample)))),
			isoFull("stco", 0, be32(1), be32(at)),
			isoFull("stsc", 0, be32(1), be32(1), be32(1), be32(1)),
			isoFull("stts", 0, be32(1), be32(1), be32(1000)),
		)}
	})
}

// TestASampleIsOnePicture decodes a single-sample sequence repeating anim.heic's first picture 2,500 times under anim.heic's
// sample entry. Each sample is one access unit with one picture, so the Go decoder must reject it at the second picture
// instead of decoding all 2,500 (~92 MB).
func TestASampleIsOnePicture(t *testing.T) {
	anim := testImage(t, "anim.heic")
	info, ok := parseSequence(anim)
	if !ok {
		t.Fatal("anim.heic does not parse as a sequence")
	}
	first := anim[info.samples[0].offset : info.samples[0].offset+info.samples[0].size]
	file := sizedSequence(boxAfter(t, anim, "pict", "hvcC"), bytes.Repeat(first, 2500), 176, 128)
	once := sizedSequence(boxAfter(t, anim, "pict", "hvcC"), first, 176, 128)
	useDecoder(t, true)
	if img, err := Decode(bytes.NewReader(once)); err != nil || img.Bounds() != image.Rect(0, 0, 176, 128) {
		t.Fatalf("the sample holding the picture once gave %v", err)
	}
	for _, r := range readers[1:] {
		var err error
		if n := allocated(func() { err = r.read(bytes.NewReader(file)) }); n > allocLimit {
			t.Errorf("%s allocated %d bytes, limit %d", r.name, n, allocLimit)
		}
		if err == nil {
			t.Errorf("%s decoded a sample of 2,500 pictures", r.name)
		}
	}
}

// u writes the n low bits of v.
func (w *rbspWriter) u(n int, v uint64) {
	for i := n - 1; i >= 0; i-- {
		w.bit(byte(v>>i) & 1)
	}
}

// trailing writes rbsp_trailing_bits and returns the RBSP.
func (w *rbspWriter) trailing() []byte {
	w.bit(1)
	for w.n%8 != 0 {
		w.bit(0)
	}
	return w.b
}

// stillOfOneSlice builds a 2048x2048 hvc1 still image containing a single CRA P-slice that references 64 missing pictures.
func stillOfOneSlice() []byte {
	sps := &rbspWriter{}
	sps.u(8, 0x01)
	sps.u(2+1+5, 1)
	sps.u(32, 0x60000000)
	sps.u(48, 0)
	sps.u(8, 93)
	for _, v := range []uint32{0, 1, 2048, 2048} {
		sps.ue(v)
	}
	sps.u(1, 0)
	for _, v := range []uint32{0, 0, 4} {
		sps.ue(v)
	}
	sps.u(1, 1)
	for _, v := range []uint32{15, 0, 0, 0, 3, 0, 3, 0, 0} {
		sps.ue(v)
	}
	sps.u(4, 0)
	sps.ue(0)
	sps.u(1, 1)
	sps.ue(0)
	sps.u(4, 0)
	pps := &rbspWriter{}
	pps.ue(0)
	pps.ue(0)
	pps.u(7, 0)
	pps.ue(0)
	pps.ue(0)
	pps.ue(0)
	pps.u(3, 0)
	pps.ue(0)
	pps.ue(0)
	pps.u(10, 0)
	pps.ue(0)
	pps.u(2, 0)
	slice := &rbspWriter{}
	slice.u(2, 0b10)
	slice.ue(0)
	slice.ue(1)
	slice.u(8, 0)
	slice.u(1, 0)
	slice.ue(16)
	slice.ue(16)
	for range 32 {
		slice.ue(0)
		slice.u(1, 1)
	}
	slice.ue(32)
	for i := range 32 {
		slice.u(8, uint64(100+i))
		slice.u(2, 0b10)
	}
	slice.u(1, 0)
	slice.ue(0)
	slice.ue(0)
	nal := func(header []byte, w *rbspWriter, tail ...byte) []byte {
		return append(append(bytes.Clone(header), escaped(w.trailing())...), tail...)
	}
	coded := nal([]byte{0x2a, 0x01}, slice, bytes.Repeat([]byte{0xFF}, 16)...)
	config := hevcConfig(2, nal([]byte{0x42, 0x01}, sps), nal([]byte{0x44, 0x01}, pps))
	item := append(be32(uint32(len(coded))), coded...)
	iinf := isoFull("iinf", 0, be16(1), isoFull("infe", 2, be16(1), be16(0), []byte("hvc1"), []byte{0}))
	ipco := isoBox("ipco", isoBox("hvcC", config), isoFull("ispe", 0, be32(2048), be32(2048)))
	iprp := isoBox("iprp", ipco, isoFull("ipma", 0, be32(1), be16(1), []byte{2, 1, 2}))
	return exifFile(iinf, idatLocation(uint32(len(item))), item, isoFull("pitm", 0, be16(1)), iprp)
}

// TestReferencesAStillCannotHaveAreRefused verifies that the Go decoder rejects a still image with a P-slice in a CRA picture
// referencing 64 missing frames, instead of fabricating 2048x2048 gray placeholder frames.
func TestReferencesAStillCannotHaveAreRefused(t *testing.T) {
	file := stillOfOneSlice()
	useDecoder(t, true)
	if cfg, err := DecodeConfig(bytes.NewReader(file)); err != nil || cfg.Width != 2048 || cfg.Height != 2048 {
		t.Fatalf("the still does not describe itself as 2048x2048: %v", err)
	}
	for _, r := range readers[1:] {
		var err error
		if n := allocated(func() { err = r.read(bytes.NewReader(file)) }); n > allocLimit {
			t.Errorf("%s allocated %d bytes, limit %d", r.name, n, allocLimit)
		}
		if err == nil {
			t.Errorf("%s decoded a P slice in a CRA picture", r.name)
		}
	}
}
