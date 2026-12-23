package heif

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"image"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	upstream "github.com/gen2brain/h265/heic"

	"github.com/lotekrelay/icebath/v2/internal/heic/hevc"
)

// copies lists the upstream files copied from github.com/gen2brain/h265/heic.
var copies = []string{
	"color.go",
	"color_amd64.go",
	"color_amd64.s",
	"color_arm64.go",
	"color_arm64.s",
	"color_noasm.go",
	"color_riscv64.go",
	"color_riscv64.s",
	"color_row.go",
	"cpu_amd64.go",
	"cpu_amd64.s",
	"grid.go",
	"heic.go",
	"image.go",
	"isobmff.go",
	"sequence.go",
	"transform.go",
}

// notCopied lists upstream files omitted here: the encoder and upstream Exif reader (icebath uses its own).
var notCopied = []string{"encode.go", "exif.go", "gridenc.go", "ycbcr.go"}

// own lists the files in this package that are not copied from upstream: container inspection and placement helpers
// for codecs decoded outside this package (such as AVIF). They have no build constraints so every target builds them.
var own = []string{"avif.go", "placement.go"}

// hardenedCopies lists copies modified from upstream: no image.RegisterFormat registration, bounded box parsers and
// associations, read allowance, one IRAP picture per item and at most one per sample, frame limits from declared sizes,
// grid canvases and alpha images bounded by the image, decoders stopped before return, tile worker panic recovery,
// transforms applied in listed order, and grid color models derived from their tiles.
var hardenedCopies = map[string]bool{
	"grid.go":      true,
	"heic.go":      true,
	"image.go":     true,
	"isobmff.go":   true,
	"sequence.go":  true,
	"transform.go": true,
}

// upstreamHEVC is the quoted import path of upstream's HEVC decoder, which the copies import from internal/heic/hevc instead.
var upstreamHEVC = strconv.Quote("github.com/gen2brain/h265/hevc")

// libraryFolder locates the github.com/gen2brain/h265/heic source directory this test builds against.
func libraryFolder(t *testing.T) string {
	t.Helper()
	pc := reflect.ValueOf(upstream.Decode).Pointer()
	file, _ := runtime.FuncForPC(pc).FileLine(pc)
	if file == "" {
		t.Fatal("cannot locate the gen2brain/h265 source file for heic.Decode")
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
		t.Fatalf("the gen2brain/h265 heic directory is not at %s: %v", folder, err)
	}
	return folder
}

// code returns a Go file printed without its comments, under this package's name and with upstream's HEVC decoder imported from
// the copy in internal/heic/hevc, so a copy is compared by its code.
func code(t *testing.T, name string, source []byte) []byte {
	t.Helper()
	files := token.NewFileSet()
	parsed, err := parser.ParseFile(files, name, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	parsed.Name.Name = "heif"
	for _, spec := range parsed.Imports {
		if spec.Path.Value == upstreamHEVC {
			spec.Path.Value = strconv.Quote("github.com/lotekrelay/icebath/v2/internal/heic/hevc")
		}
	}
	var out bytes.Buffer
	if err := printer.Fprint(&out, files, parsed); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out.Bytes()
}

// sources returns the sorted names of the non-test Go and assembly files in dir.
func sources(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && (strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".s")) && !strings.HasSuffix(name, "_test.go") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// TestTheCopiesAreTheLibrarysFiles verifies each copy matches its upstream file apart from comments and the package name,
// each hardened copy still differs from upstream, and the assembly and license files match upstream byte for byte.
func TestTheCopiesAreTheLibrarysFiles(t *testing.T) {
	folder := libraryFolder(t)
	for _, name := range append(slices.Clone(copies), "LICENSE") {
		path := filepath.Join(folder, name)
		if name == "LICENSE" {
			path = filepath.Join(filepath.Dir(folder), name)
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, err := os.ReadFile(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.HasSuffix(name, ".go") {
			want, got = code(t, name, want), code(t, name, got)
			if hardenedCopies[name] {
				if bytes.Equal(got, want) {
					t.Errorf("%s matches upstream code, drop it from hardenedCopies", name)
				}
				continue
			}
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from %s, copy it again and keep only the package name", name, path)
		}
	}
}

// TestTheCopiesAreAllTheLibrarysFiles verifies copies and notCopied cover every upstream source file, copies and own
// cover every local source file, and no local file collides with an upstream filename.
func TestTheCopiesAreAllTheLibrarysFiles(t *testing.T) {
	folder := libraryFolder(t)
	all := append(slices.Clone(copies), notCopied...)
	slices.Sort(all)
	if got := sources(t, folder); !slices.Equal(got, all) {
		t.Errorf("the source files in %s are %v, copies and notCopied list %v", folder, got, all)
	}
	here := append(slices.Clone(copies), own...)
	slices.Sort(here)
	if got := sources(t, "."); !slices.Equal(got, here) {
		t.Errorf("the source files here are %v, copies and own list %v", got, here)
	}
	for _, name := range own {
		if slices.Contains(all, name) {
			t.Errorf("%s is listed in own but also exists in the upstream package", name)
		}
	}
}

// unloaded is a stub importer that skips loading packages, so type-checking sees only the given files.
type unloaded struct{}

func (unloaded) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	return nil, errors.New("not loaded")
}

// TestTheCopiesBuildEverywhere verifies that every target, with and without the noasm tag and with each riscv64 profile, builds
// the matching upstream copies and every local own file without duplicate or undefined declarations.
func TestTheCopiesBuildEverywhere(t *testing.T) {
	folder := libraryFolder(t)
	targets := [][2]string{
		{"linux", "amd64"}, {"linux", "arm64"}, {"linux", "386"}, {"linux", "arm"}, {"linux", "riscv64"}, {"linux", "loong64"},
		{"linux", "mips"}, {"linux", "ppc64le"}, {"darwin", "amd64"}, {"darwin", "arm64"}, {"ios", "arm64"}, {"windows", "amd64"},
		{"windows", "arm64"}, {"windows", "386"}, {"android", "arm64"}, {"android", "amd64"}, {"android", "arm"},
		{"android", "386"}, {"freebsd", "amd64"}, {"netbsd", "amd64"}, {"openbsd", "amd64"},
	}
	fset := token.NewFileSet()
	parsed := map[string]*ast.File{}
	for _, target := range targets {
		profiles := [][]string{nil}
		if target[1] == "riscv64" {
			profiles = append(profiles, []string{"riscv64.rva23u64"})
		}
		for _, tags := range [][]string{{"goolm"}, {"goolm", "noasm"}} {
			for _, profile := range profiles {
				ctx := build.Default
				ctx.GOOS, ctx.GOARCH, ctx.BuildTags, ctx.ToolTags = target[0], target[1], tags, profile
				config := fmt.Sprintf("%s/%s tags=%s profile=%s", target[0], target[1], strings.Join(tags, ","), strings.Join(profile, ","))
				var ours, theirs []string
				var files []*ast.File
				for _, name := range sources(t, ".") {
					built, err := ctx.MatchFile(".", name)
					built = built && err == nil
					switch {
					case slices.Contains(own, name) && !built:
						t.Errorf("%s: %s is not built, local own files must not have build constraints", config, name)
					case !slices.Contains(own, name) && built:
						ours = append(ours, name)
					}
					if !built || !strings.HasSuffix(name, ".go") {
						continue
					}
					f, ok := parsed[name]
					if !ok {
						var err error
						if f, err = parser.ParseFile(fset, name, nil, parser.SkipObjectResolution); err != nil {
							t.Fatal(err)
						}
						parsed[name] = f
					}
					files = append(files, f)
				}
				for _, name := range sources(t, folder) {
					if ok, err := ctx.MatchFile(folder, name); err == nil && ok && !slices.Contains(notCopied, name) {
						theirs = append(theirs, name)
					}
				}
				if !slices.Equal(ours, theirs) {
					t.Errorf("%s: upstream builds %v and the copies build %v, follow upstream's build constraints", config, theirs, ours)
				}
				var found []string
				conf := types.Config{
					Importer: unloaded{},
					Error: func(err error) {
						var typed types.Error
						if errors.As(err, &typed) && !strings.HasPrefix(typed.Msg, "could not import ") {
							found = append(found, err.Error())
						}
					},
				}
				conf.Check("github.com/lotekrelay/icebath/v2/internal/heic/heif", fset, files, nil)
				if len(found) > 0 {
					t.Errorf("%s: the copies %v with %v do not build: %s", config, ours, own, strings.Join(found, "; "))
				}
			}
		}
	}
}

func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// box frames the joined parts as an ISOBMFF box of type typ.
func box(typ string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	return append(append(be32(uint32(8+len(body))), typ...), body...)
}

// full frames the joined parts as an ISOBMFF full box of type typ with the given version and no flags.
func full(typ string, version byte, parts ...[]byte) []byte {
	return box(typ, append([][]byte{{version, 0, 0, 0}}, parts...)...)
}

// TestIlocRefusesExtentsItsBytesCannotHold verifies an iloc entry is refused when its extent count exceeds remaining bytes,
// repeats a zero-byte extent, or duplicates an already-located item.
func TestIlocRefusesExtentsItsBytesCannotHold(t *testing.T) {
	cases := []struct {
		name string
		iloc []byte
		ok   bool
	}{
		{"one extent", full("iloc", 1, []byte{0x44, 0}, be16(1), be16(1), be16(0), be16(0), be16(1), be32(0), be32(4)), true},
		{"count past its bytes", full("iloc", 1, []byte{0x44, 0}, be16(1), be16(1), be16(0), be16(0), be16(0xFFFF), be32(0), be32(4)), false},
		{"empty extents", full("iloc", 1, []byte{0, 0}, be16(1), be16(1), be16(0), be16(0), be16(0xFFFF)), false},
		{"one empty extent", full("iloc", 1, []byte{0, 0}, be16(1), be16(1), be16(0), be16(0), be16(1)), true},
		{"item located twice", full("iloc", 1, []byte{0, 0}, be16(2), be16(1), be16(0), be16(0), be16(1), be16(1), be16(0), be16(0),
			be16(1)), false},
	}
	for _, c := range cases {
		m := &metaBox{items: map[uint32]*item{}}
		if err := m.parseIloc(c.iloc[8:]); (err == nil) != c.ok {
			t.Errorf("%s: parseIloc = %v, want success %v", c.name, err, c.ok)
		}
	}
}

// TestIrefRefusesCountsItsBytesCannotHold verifies a reference count past remaining bytes is refused before adding anything.
func TestIrefRefusesCountsItsBytesCannotHold(t *testing.T) {
	m := &metaBox{items: map[uint32]*item{}}
	if err := m.parseIref(full("iref", 0, box("dimg", be16(1), be16(0xFFFF)))[8:]); err == nil || len(m.refs) != 0 {
		t.Errorf("parseIref = %v with %d references, want an error and none", err, len(m.refs))
	}
	if err := m.parseIref(full("iref", 0, box("dimg", be16(1), be16(2), be16(2), be16(3)))[8:]); err != nil ||
		len(m.refs) != 1 || !slices.Equal(m.refs[0].to, []uint32{2, 3}) {
		t.Errorf("parseIref = %v, %v, want one reference to 2 and 3", err, m.refs)
	}
}

// TestIpmaRefusesAnItemAssociatedTwice verifies a second ipma entry for one item is refused, so its associations cannot grow.
func TestIpmaRefusesAnItemAssociatedTwice(t *testing.T) {
	entry := append(be16(1), 1, 1)
	m := &metaBox{items: map[uint32]*item{}}
	if err := m.parseIpma(full("ipma", 0, be32(2), entry, entry)[8:]); err == nil {
		t.Error("parseIpma accepted one item associated twice")
	}
}

// TestMetaRefusesMoreItemsThanAnImageHolds verifies the items a meta box describes stop at maxItems.
func TestMetaRefusesMoreItemsThanAnImageHolds(t *testing.T) {
	m := &metaBox{items: map[uint32]*item{}}
	for id := range uint32(maxItems) {
		if m.item(id) == nil {
			t.Fatalf("item %d was refused below the limit", id)
		}
	}
	if m.item(maxItems) != nil {
		t.Error("an item past maxItems was added")
	}
}

// TestTheAllowanceBoundsOverlappingExtents verifies that gathering an item with whole-file extents stops once reads
// exceed the allowance instead of copying the file for every extent.
func TestTheAllowanceBoundsOverlappingExtents(t *testing.T) {
	file := make([]byte, 4<<20)
	src := memSource(file)
	it := &item{extents: slices.Repeat([]extent{{off: 0, len: 0}}, 64)}
	m := &metaBox{}
	if _, err := m.data(it, src); err == nil {
		t.Error("64 whole-file extents on a 4 MiB file were gathered past twice its size")
	}
	it.extents = it.extents[:2]
	if b, err := m.data(it, memSource(file)); err != nil || len(b) != 2*len(file) {
		t.Errorf("two extents gave %d bytes and %v, want %d", len(b), err, 2*len(file))
	}
}

// TestLayoutRefusesRunsThatDoNotIncrease verifies a sample-to-chunk table must start at chunk 1 and increase, and that a valid
// one lays the samples out chunk by chunk.
func TestLayoutRefusesRunsThatDoNotIncrease(t *testing.T) {
	base := track{count: 4, uniform: 10, offsets: []uint64{100, 200, 300}}
	for _, runs := range [][]chunkRun{{{2, 1}}, {{1, 1}, {1, 2}}, {{1, 1}, {3, 1}, {2, 1}}} {
		tr := base
		tr.runs = runs
		if err := tr.layout(1000); err == nil {
			t.Errorf("runs %v were accepted", runs)
		}
	}
	tr := base
	tr.runs = []chunkRun{{1, 1}, {2, 2}, {3, 1}}
	if err := tr.layout(1000); err != nil {
		t.Fatal(err)
	}
	want := []extent{{100, 10}, {200, 10}, {210, 10}, {300, 10}}
	if !slices.Equal(tr.samples, want) {
		t.Errorf("samples are %v, want %v", tr.samples, want)
	}
}

// TestDeltasFollowTheRuns verifies sample durations come from the stts runs in order, with zero past the last run.
func TestDeltasFollowTheRuns(t *testing.T) {
	tr := track{timing: []sttsRun{{2, 10}, {0, 99}, {1, 20}}}
	if got, want := tr.deltas(5), []uint32{10, 10, 20, 0, 0}; !slices.Equal(got, want) {
		t.Errorf("deltas = %v, want %v", got, want)
	}
	tr = track{timing: []sttsRun{{0xFFFFFFFF, 7}}}
	if got := tr.deltas(3); !slices.Equal(got, []uint32{7, 7, 7}) {
		t.Errorf("deltas = %v, want three of 7", got)
	}
}

// TestTracksAndSamplesAreBounded verifies a movie refuses more than maxTracks tracks and a track more than maxSamples samples.
func TestTracksAndSamplesAreBounded(t *testing.T) {
	if _, err := parseMoov(bytes.Repeat(box("trak"), maxTracks+1)); err == nil {
		t.Error("a movie of more than maxTracks tracks was read")
	}
	if _, err := parseMoov(bytes.Repeat(box("trak"), maxTracks)); err != nil {
		t.Errorf("a movie of maxTracks tracks was refused: %v", err)
	}
	var tr track
	if err := tr.parseStbl(full("stsz", 0, be32(1), be32(maxSamples+1))); err == nil {
		t.Error("a track of more than maxSamples samples was read")
	}
}

// TestCodedLimitFollowsTheDeclaredSize verifies a picture may hold the declared area rounded up to whole 64-sample blocks, never
// more than the file's limit, and that a declared size of zero or past any image is refused.
func TestCodedLimitFollowsTheDeclaredSize(t *testing.T) {
	f := &file{frameSizeLimit: 1 << 20}
	cases := []struct {
		w, h  int64
		limit int
		ok    bool
	}{
		{64, 48, 64 * 64, true},
		{65, 1, 128 * 64, true},
		{1024, 1024, 1 << 20, true},
		{1025, 1024, 0, false},
		{0, 10, 0, false},
		{maxDeclared + 1, 1, 0, false},
	}
	for _, c := range cases {
		limit, err := f.codedLimit(c.w, c.h)
		if (err == nil) != c.ok || err == nil && limit != c.limit {
			t.Errorf("codedLimit(%d, %d) = %d, %v, want %d and success %v", c.w, c.h, limit, err, c.limit, c.ok)
		}
	}
}

// TestTilesMustFitTheCanvas verifies a grid's tiles must share one declared size and cover the canvas with less than a tile, and
// at most the canvas again, left over.
func TestTilesMustFitTheCanvas(t *testing.T) {
	grid := func(sizes ...[2]uint32) (*file, []uint32) {
		m := &metaBox{items: map[uint32]*item{}}
		var ids []uint32
		for i, s := range sizes {
			m.props = append(m.props, property{typ: "ispe", w: s[0], h: s[1]})
			id := uint32(i + 1)
			m.items[id] = &item{id: id, props: []itemProp{{idx: uint16(i)}}}
			ids = append(ids, id)
		}
		return &file{meta: m}, ids
	}
	cases := []struct {
		name  string
		g     gridInfo
		sizes [][2]uint32
		ok    bool
	}{
		{"exact", gridInfo{rows: 1, cols: 2, w: 128, h: 64}, [][2]uint32{{64, 64}, {64, 64}}, true},
		{"overhang", gridInfo{rows: 1, cols: 2, w: 100, h: 60}, [][2]uint32{{64, 64}, {64, 64}}, true},
		{"short", gridInfo{rows: 1, cols: 2, w: 129, h: 64}, [][2]uint32{{64, 64}, {64, 64}}, false},
		{"a whole tile past", gridInfo{rows: 1, cols: 2, w: 64, h: 64}, [][2]uint32{{64, 64}, {64, 64}}, false},
		{"one tile far past", gridInfo{rows: 1, cols: 1, w: 16, h: 16}, [][2]uint32{{4096, 16}}, false},
		{"sizes differ", gridInfo{rows: 1, cols: 2, w: 128, h: 64}, [][2]uint32{{64, 64}, {64, 32}}, false},
	}
	for _, c := range cases {
		f, ids := grid(c.sizes...)
		if err := f.tilesFit(c.g, ids); (err == nil) != c.ok {
			t.Errorf("%s: tilesFit = %v, want success %v", c.name, err, c.ok)
		}
	}
}

// TestTheConfigurationRecordCarriesNoPictures verifies a coded slice in an hvcC is refused rather than decoded.
func TestTheConfigurationRecordCarriesNoPictures(t *testing.T) {
	var d hevc.Decoder
	if err := feedConfig(&d, &hevc.Config{NALUnits: [][]byte{{0x26, 0x01, 0x80}}}); err == nil {
		t.Error("an IDR slice in the configuration record was decoded")
	}
	if err := feedConfig(&d, &hevc.Config{NALUnits: [][]byte{{0x40, 0x09}}}); err != nil {
		t.Errorf("a parameter set of another layer was refused: %v", err)
	}
}

// required returns the version of a module that the repository's go.mod requires.
func required(t *testing.T, module string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(b)) {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == module {
			return f[1]
		}
		if len(f) >= 3 && f[0] == "require" && f[1] == module {
			return f[2]
		}
	}
	t.Fatalf("go.mod does not require %s", module)
	return ""
}

// testFiles returns HEIC test images from github.com/gen2brain/h265 and from github.com/gen2brain/heic at the version
// required by go.mod in the module cache.
func testFiles(t *testing.T) []string {
	t.Helper()
	folder := libraryFolder(t)
	ours, err := filepath.Glob(filepath.Join(folder, "testdata", "*.heic"))
	if err != nil || len(ours) == 0 {
		t.Fatalf("no gen2brain/h265 test images in %s: %v", folder, err)
	}
	heic := filepath.Join(filepath.Dir(filepath.Dir(folder)), "heic@"+required(t, "github.com/gen2brain/heic"), "testdata")
	theirs, err := filepath.Glob(filepath.Join(heic, "*.heic"))
	if err != nil || len(theirs) == 0 {
		t.Fatalf("no gen2brain/heic test images in %s: %v", heic, err)
	}
	return append(ours, theirs...)
}

// samePixels reports whether two decodes are the same image: the same type, bounds and samples.
func samePixels(a, b image.Image) bool {
	if reflect.TypeOf(a) != reflect.TypeOf(b) || a.Bounds() != b.Bounds() {
		return false
	}
	r := a.Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if color.NRGBA64Model.Convert(a.At(x, y)) != color.NRGBA64Model.Convert(b.At(x, y)) {
				return false
			}
		}
	}
	return true
}

// TestTheCopiesDecodeAsUpstreamDoes decodes every test image of both libraries with this package and with github.com/gen2brain/h265
// itself, with and without AutoRotate. The hardening refuses only malformed files, so on these nothing may differ: the same
// configuration, the same pixels, the same frames, delays and loop count. With AutoRotate, DecodeConfig must report the size
// Decode returns.
func TestTheCopiesDecodeAsUpstreamDoes(t *testing.T) {
	for _, path := range testFiles(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)
		cfg, err := DecodeConfig(bytes.NewReader(data))
		theirCfg, theirErr := upstream.DecodeConfig(bytes.NewReader(data))
		if err != nil || theirErr != nil || cfg != theirCfg {
			t.Errorf("%s: DecodeConfig = %v, %v, upstream %v, %v", name, cfg, err, theirCfg, theirErr)
		}
		for _, rotate := range []bool{false, true} {
			o := Options{AutoRotate: rotate}
			theirOptions := upstream.Options{AutoRotate: rotate}
			img, err := Decode(bytes.NewReader(data), o)
			theirImg, theirErr := upstream.Decode(bytes.NewReader(data), theirOptions)
			if err != nil || theirErr != nil || !samePixels(img, theirImg) {
				t.Errorf("%s AutoRotate=%v: Decode = %v, upstream %v, or the images differ", name, rotate, err, theirErr)
				continue
			}
			if cfg, err := DecodeConfig(bytes.NewReader(data), o); err != nil || cfg.Width != img.Bounds().Dx() ||
				cfg.Height != img.Bounds().Dy() || cfg.ColorModel != img.ColorModel() {
				t.Errorf("%s AutoRotate=%v: DecodeConfig = %v, %v, Decode returns %v", name, rotate, cfg, err, img.Bounds())
			}
			all, err := DecodeAll(bytes.NewReader(data), o)
			theirAll, theirErr := upstream.DecodeAll(bytes.NewReader(data), theirOptions)
			if err != nil || theirErr != nil || len(all.Image) != len(theirAll.Image) || !slices.Equal(all.Delay, theirAll.Delay) ||
				all.LoopCount != theirAll.LoopCount {
				t.Errorf("%s AutoRotate=%v: DecodeAll differs from upstream (%v, %v)", name, rotate, err, theirErr)
				continue
			}
			for i := range all.Image {
				if !samePixels(all.Image[i], theirAll.Image[i]) {
					t.Errorf("%s AutoRotate=%v: DecodeAll frame %d differs from upstream", name, rotate, i)
				}
			}
		}
	}
}

// planarBytes returns the ToYCbCr planes, each row cropped to the image, in raw YUV planar order.
func planarBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	img, err := Decode(bytes.NewReader(data), Options{ToYCbCr: true})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	var out []byte
	add := func(pix []uint8, stride, w, h int) {
		for y := range h {
			out = append(out, pix[y*stride:y*stride+w]...)
		}
	}
	addYCbCr := func(m *image.YCbCr) {
		w, h := m.Rect.Dx(), m.Rect.Dy()
		cw, ch := w, h
		switch m.SubsampleRatio {
		case image.YCbCrSubsampleRatio420:
			cw, ch = (w+1)/2, (h+1)/2
		case image.YCbCrSubsampleRatio422:
			cw = (w + 1) / 2
		}
		add(m.Y, m.YStride, w, h)
		add(m.Cb, m.CStride, cw, ch)
		add(m.Cr, m.CStride, cw, ch)
	}
	switch m := img.(type) {
	case *image.Gray:
		add(m.Pix, m.Stride, m.Rect.Dx(), m.Rect.Dy())
	case *image.YCbCr:
		addYCbCr(m)
	case *image.NYCbCrA:
		addYCbCr(&m.YCbCr)
	default:
		t.Fatalf("ToYCbCr returned %T", img)
	}
	return out
}

// TestTheCopiesDecodeToTheReferencePlanes decodes each github.com/gen2brain/h265 test image to its bitstream planes
// and compares their digest against testdata/planes.md5 (generated from libde265) to confirm hardened decoding matches sample for sample.
func TestTheCopiesDecodeToTheReferencePlanes(t *testing.T) {
	folder := filepath.Join(libraryFolder(t), "testdata")
	f, err := os.Open(filepath.Join(folder, "planes.md5"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	checked := 0
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) != 2 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(folder, fields[1]))
		if err != nil {
			t.Fatal(err)
		}
		sum := md5.Sum(planarBytes(t, data))
		if got := hex.EncodeToString(sum[:]); got != fields[0] {
			t.Errorf("%s: the planes have digest %s, libde265's %s", fields[1], got, fields[0])
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("planes.md5 is empty")
	}
}

// TestIpmaAssociationsAreBounded parses an ipma of 4096 items with 255 one-byte associations each, which passes maxAssociations.
// It must be refused, and what it allocated before that must stay within a few megabytes.
func TestIpmaAssociationsAreBounded(t *testing.T) {
	var entries []byte
	for id := range 4096 {
		entries = append(entries, be16(uint16(id+1))...)
		entries = append(entries, 255)
		entries = append(entries, bytes.Repeat([]byte{1}, 255)...)
	}
	box := full("ipma", 0, be32(4096), entries)
	m := &metaBox{items: map[uint32]*item{}}
	var err error
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = m.parseIpma(box[8:])
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Error("1,044,480 associations were read")
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 4<<20 {
		t.Errorf("parsing them allocated %d bytes, limit %d", n, 4<<20)
	}
}

// parsed parses a named test image from either testdata directory.
func parsed(t *testing.T, name string) *file {
	t.Helper()
	for _, path := range testFiles(t) {
		if filepath.Base(path) != name {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parse(memSource(data))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return f
	}
	t.Fatalf("no test image %s", name)
	return nil
}

// declare gives an item a new ispe of w by h, in place of the one it had.
func declare(f *file, it *item, w, h uint32) {
	f.meta.props = append(f.meta.props, property{typ: "ispe", w: w, h: h})
	for i, ip := range it.props {
		if p := f.meta.propAt(ip); p != nil && p.typ == "ispe" {
			it.props[i].idx = uint16(len(f.meta.props) - 1)
		}
	}
}

// TestImagesLargerThanTheirBoundAreRefused decodes images with parts declaring larger dimensions than the bounded image:
// alpha.heic with an 8192x8192 alpha ispe, test.heic with a 64x64 grid ispe under a 1346x1346 canvas, and anim.heic with
// an alpha track wider than its picture track. Each must fail before decoding the oversized part.
func TestImagesLargerThanTheirBoundAreRefused(t *testing.T) {
	f := parsed(t, "alpha.heic")
	it, err := f.primary()
	if err != nil {
		t.Fatal(err)
	}
	a := f.alphaOf(it.id)
	if a == nil {
		t.Fatal("alpha.heic has no alpha item")
	}
	if _, _, err := f.decodeItemImage(it, Options{}); err != nil {
		t.Fatalf("unmodified alpha.heic: %v", err)
	}
	declare(f, a, 8192, 8192)
	if _, _, err := f.decodeItemImage(it, Options{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an alpha item larger than its image gave %v, want ErrInvalid", err)
	}

	f = parsed(t, "test.heic")
	if it, err = f.primary(); err != nil || it.typ != "grid" {
		t.Fatalf("test.heic's primary item is not a grid: %v", err)
	}
	declare(f, it, 64, 64)
	if _, err := f.decodeImage(it); !errors.Is(err, ErrInvalid) {
		t.Errorf("a grid canvas larger than its ispe gave %v, want ErrInvalid", err)
	}

	f = parsed(t, "anim.heic")
	pict := f.movie.pictTrack()
	at := f.movie.alphaTrack(pict.id)
	if at == nil {
		t.Fatal("anim.heic has no alpha track")
	}
	at.width = pict.width + 16
	if _, err := f.decodeSequence(Options{}, 1); !errors.Is(err, ErrInvalid) {
		t.Errorf("an alpha track wider than its pictures gave %v, want ErrInvalid", err)
	}
}

// TestTransformsApplyInTheirListedOrder applies a clean aperture and a quarter turn to a 4x4 image in both orders. ISO/IEC
// 23008-12 applies an item's transforms in the order ipma lists them, so cropping the left half of the middle rows and then
// turning differs from turning and then cropping. clip may apply the aperture to the planes only when it comes first.
func TestTransformsApplyInTheirListedOrder(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for y := range 4 {
		for x := range 4 {
			src.SetNRGBA(x, y, color.NRGBA{R: uint8(10*y + x), A: 255})
		}
	}
	// A 2x2 aperture one sample left of centre: columns 0 and 1 of rows 1 and 2.
	clap := property{typ: "clap", clap: [8]uint32{2, 1, 2, 1, ^uint32(0), 1, 0, 1}}
	irot := property{typ: "irot", angle: 1}
	for _, c := range []struct {
		name  string
		props []property
		want  [2][2]uint8
		early bool
	}{
		{"aperture then turn", []property{clap, irot}, [2][2]uint8{{11, 21}, {10, 20}}, true},
		{"turn then aperture", []property{irot, clap}, [2][2]uint8{{2, 12}, {1, 11}}, false},
	} {
		f := &file{meta: &metaBox{props: c.props}}
		it := &item{props: []itemProp{{idx: 0}, {idx: 1}}}
		if got := f.leading(it) != nil; got != c.early {
			t.Errorf("%s: clip may apply the aperture: %v, want %v", c.name, got, c.early)
		}
		if w, h, err := f.transformed(it, 4, 4, false); err != nil || w != 2 || h != 2 {
			t.Errorf("%s: transformed = %dx%d, %v, want 2x2", c.name, w, h, err)
		}
		img, err := f.transform(it, src, false)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got [2][2]uint8
		for y := range 2 {
			for x := range 2 {
				got[y][x] = img.(*image.NRGBA).NRGBAAt(x, y).R
			}
		}
		if got != c.want {
			t.Errorf("%s: the image is %v, want %v", c.name, got, c.want)
		}
	}
}

// TestABoxLargerThanAnyFileIsRefused verifies a 64-bit box largesize past math.MaxInt64 or smaller than
// its 16-byte header is refused instead of wrapping negative and reading trailing bytes as a meta payload.
func TestABoxLargerThanAnyFileIsRefused(t *testing.T) {
	ftyp := box("ftyp", []byte("heic"), be32(0), []byte("mif1heic"))
	hdlr := full("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
	pitm := full("pitm", 0, be16(1))
	iinf := full("iinf", 0, be16(1), full("infe", 2, be16(1), be16(0), []byte("hvc1"), []byte{0}))
	ipco := box("ipco", full("ispe", 0, be32(64), be32(48)))
	ipma := full("ipma", 0, be32(1), be16(1), []byte{1, 1})
	meta := full("meta", 0, hdlr, pitm, iinf, box("iprp", ipco, ipma))

	valid := append(slices.Clone(ftyp), meta...)
	cfg, err := DecodeConfig(bytes.NewReader(valid))
	if err != nil || cfg.Width != 64 || cfg.Height != 48 {
		t.Fatalf("valid baseline DecodeConfig = %dx%d, %v, want 64x48", cfg.Width, cfg.Height, err)
	}

	for _, c := range []struct {
		name string
		size uint64
	}{
		{"past int64 max", 0x8000000000000010},
		{"uint64 max", 0xFFFFFFFFFFFFFFFF},
		{"smaller than header", 15},
	} {
		stream := bytes.Join([][]byte{ftyp, be32(1), []byte("meta"), be64(c.size), meta[8:]}, nil)
		var seen []string
		err := eachBoxReader(bytes.NewReader(stream), func(typ string, _ int64, _ io.Reader) error {
			seen = append(seen, typ)
			return nil
		})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: eachBoxReader = %v, want ErrInvalid", c.name, err)
		}
		if !slices.Equal(seen, []string{"ftyp"}) {
			t.Errorf("%s: eachBoxReader visited %v, want [ftyp]", c.name, seen)
		}
		if _, err := DecodeConfig(bytes.NewReader(stream)); err == nil {
			t.Errorf("%s: DecodeConfig succeeded on an invalid meta largesize", c.name)
		}
	}
}
