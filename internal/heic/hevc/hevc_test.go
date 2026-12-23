package hevc

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"math/bits"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	upstream "github.com/gen2brain/h265/hevc"
)

// copies lists the decoder files copied from the hevc package of github.com/gen2brain/h265 v0.3.2.
var copies = []string{
	"accel.go", "cabac.go", "cabac_tables.go", "config.go", "cpu_amd64.s", "ctu.go", "deblock.go", "deblock_amd64.s",
	"deblock_arm64.s", "deblock_riscv64.s", "decoder.go", "dequant_amd64.s", "dequant_arm64.s", "dequant_riscv64.s",
	"dpb.go", "dsp.go", "dsp_amd64.go", "dsp_arm64.go", "dsp_noasm.go", "dsp_riscv64.go", "frames.go", "getbits.go",
	"headers.go", "idct_amd64.s", "idct_arm64.s", "idct_riscv64.s", "inter.go", "interpred.go", "interpred_amd64.s",
	"interpred_arm64.s", "interpred_bi_amd64.s", "interpred_bi_arm64.s", "interpred_bi_riscv64.s", "interpred_copy_amd64.s",
	"interpred_copy_arm64.s", "interpred_copy_riscv64.s", "interpred_riscv64.s", "interpred_tap_amd64.s", "interpred_tap_arm64.s",
	"interpred_tap_riscv64.s", "interpred_tapv_amd64.s", "interpred_tapv_arm64.s", "interpred_tapv_riscv64.s", "intrapred.go",
	"intrapred_amd64.s", "intrapred_arm64.s", "intrapred_riscv64.s", "itransform.go", "itransform_amd64.s", "itransform_arm64.s",
	"itransform_riscv64.s", "mvpred.go", "nal.go", "picture.go", "residual.go", "sao.go", "scaling.go", "scan.go", "slice.go",
	"transpose_amd64.s", "transpose_arm64.s", "transpose_riscv64.s", "video.go", "wavefront.go",
}

// notCopied lists the upstream HEVC encoder source and assembly files left out because icebath only decodes HEVC.
var notCopied = []string{
	"cabacenc.go",
	"deblockenc.go",
	"encoder.go",
	"headersenc.go",
	"lossyenc.go",
	"pcmenc.go",
	"putbits.go",
	"rdoq.go",
	"residualenc.go",
	"saoenc.go",
	"satd_amd64.s",
	"satd_arm64.s",
	"satd_riscv64.s",
	"sse_amd64.s",
	"sse_arm64.s",
	"sse_riscv64.s",
	"transformenc.go",
	"transformenc_amd64.s",
	"transformenc_arm64.s",
	"transformenc_riscv64.s",
	"wavefrontenc.go",
}

// hardenedCopies lists the copies modified from upstream: bounds checks on parameter sets, slice headers, and scaling lists,
// IRAP intra checks, missing-reference DPB limits, single-pass entry point conversion, worker panic recovery, removed encoder DSP hooks
// and encoder tables, and decoding tables and kernels built on first use instead of when the package is imported.
var hardenedCopies = map[string]bool{
	"cabac.go":       true,
	"ctu.go":         true,
	"deblock.go":     true,
	"decoder.go":     true,
	"dsp.go":         true,
	"dsp_amd64.go":   true,
	"dsp_arm64.go":   true,
	"dsp_riscv64.go": true,
	"frames.go":      true,
	"headers.go":     true,
	"interpred.go":   true,
	"itransform.go":  true,
	"residual.go":    true,
	"scaling.go":     true,
	"scan.go":        true,
	"slice.go":       true,
	"video.go":       true,
	"wavefront.go":   true,
}

// libraryFolder locates the github.com/gen2brain/h265/hevc source directory this test builds against.
func libraryFolder(t *testing.T) string {
	t.Helper()
	pc := reflect.ValueOf(upstream.ParseConfig).Pointer()
	file, _ := runtime.FuncForPC(pc).FileLine(pc)
	if file == "" {
		t.Fatal("cannot locate the gen2brain/h265 source file for hevc.ParseConfig")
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
	if _, err := os.Stat(filepath.Join(folder, "decoder.go")); err != nil {
		t.Fatalf("the gen2brain/h265 hevc directory is not at %s: %v", folder, err)
	}
	return folder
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

// TestTheCopiesAreTheLibrarysFiles verifies each copy matches its upstream file apart from comments, each hardened copy
// still differs from upstream, and the assembly and license files match upstream byte for byte.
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
			t.Errorf("%s differs from %s, copy it again", name, path)
		}
	}
}

// TestTheCopiesAreAllTheLibrarysFiles verifies copies and notCopied account for every upstream source file, and copies matches the local files.
func TestTheCopiesAreAllTheLibrarysFiles(t *testing.T) {
	folder := libraryFolder(t)
	all := append(slices.Clone(copies), notCopied...)
	slices.Sort(all)
	if got := sources(t, folder); !slices.Equal(got, all) {
		t.Errorf("the source files in %s are %v, copies and notCopied list %v", folder, got, all)
	}
	want := slices.Sorted(slices.Values(copies))
	if got := sources(t, "."); !slices.Equal(got, want) {
		t.Errorf("the source files here are %v, copies lists %v", got, want)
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

// textSymbol matches the name of a function an assembly file defines.
var textSymbol = regexp.MustCompile(`(?m)^TEXT\s+·(\w+)\(SB\)`)

// TestTheCopiesBuildEverywhere verifies that every target, with and without the noasm tag and with each riscv64 profile, builds
// the matching upstream copies without duplicate or undefined declarations, and that bodiless Go declarations match the assembly symbols.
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
				var ours, theirs, text, bodiless []string
				var files []*ast.File
				for _, name := range sources(t, ".") {
					if ok, err := ctx.MatchFile(".", name); err != nil || !ok {
						continue
					}
					ours = append(ours, name)
					if strings.HasSuffix(name, ".s") {
						b, err := os.ReadFile(name)
						if err != nil {
							t.Fatal(err)
						}
						for _, m := range textSymbol.FindAllSubmatch(b, -1) {
							text = append(text, string(m[1]))
						}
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
					for _, decl := range f.Decls {
						if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body == nil && fn.Recv == nil {
							bodiless = append(bodiless, fn.Name.Name)
						}
					}
				}
				for _, name := range sources(t, folder) {
					if ok, err := ctx.MatchFile(folder, name); err == nil && ok && !slices.Contains(notCopied, name) {
						theirs = append(theirs, name)
					}
				}
				if !slices.Equal(ours, theirs) {
					t.Errorf("%s: upstream builds %v and the copies build %v, follow upstream's build constraints", config, theirs, ours)
				}
				slices.Sort(text)
				slices.Sort(bodiless)
				if !slices.Equal(text, bodiless) {
					t.Errorf("%s: the assembly defines %v and the Go files declare %v without a body", config, text, bodiless)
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
				conf.Check("github.com/lotekrelay/icebath/v2/internal/heic/hevc", fset, files, nil)
				if len(found) > 0 {
					t.Errorf("%s: the copies %v do not build: %s", config, ours, strings.Join(found, "; "))
				}
			}
		}
	}
}

// shot is what a decoded picture is compared by: its geometry, format and flags, and a digest of its planes.
type shot struct {
	geometry [10]int
	corrupt  bool
	planes   [32]byte
}

// digest hashes the 8-bit and 16-bit picture planes, each prefixed with its length.
func digest(p8 [3][]uint8, p16 [3][]uint16) [32]byte {
	h := sha256.New()
	for _, p := range p8 {
		fmt.Fprintf(h, "%d|", len(p))
		h.Write(p)
	}
	for _, p := range p16 {
		fmt.Fprintf(h, "%d|", len(p))
		b := make([]byte, 0, 2*len(p))
		for _, v := range p {
			b = append(b, byte(v), byte(v>>8))
		}
		h.Write(b)
	}
	return [32]byte(h.Sum(nil))
}

func shotOf(p *Picture) shot {
	return shot{[10]int{p.Width, p.Height, p.CropX, p.CropY, p.CropW, p.CropH, p.ChromaFormat, p.BitDepth, p.BitDepthC, p.POC},
		p.Corrupt, digest([3][]uint8{p.Y, p.Cb, p.Cr}, [3][]uint16{p.Y16, p.Cb16, p.Cr16})}
}

func upstreamShot(p *upstream.Picture) shot {
	return shot{[10]int{p.Width, p.Height, p.CropX, p.CropY, p.CropW, p.CropH, p.ChromaFormat, p.BitDepth, p.BitDepthC, p.POC},
		p.Corrupt, digest([3][]uint8{p.Y, p.Cb, p.Cr}, [3][]uint16{p.Y16, p.Cb16, p.Cr16})}
}

// decodeStream decodes an Annex B stream with the copy to its end, collecting every picture and every error.
func decodeStream(data []byte) ([]shot, error) {
	var (
		d    Decoder
		out  []shot
		errs error
	)
	keep := func(pics []*Picture, err error) {
		for _, p := range pics {
			out = append(out, shotOf(p))
			p.Release()
		}
		errs = errors.Join(errs, err)
	}
	for _, nal := range SplitAnnexB(data) {
		keep(d.DecodeNAL(nal))
	}
	keep(d.Flush())
	return out, errs
}

// decodeUpstream decodes an Annex B stream with upstream's decoder to its end, collecting every picture and every error.
func decodeUpstream(data []byte) ([]shot, error) {
	var (
		d    upstream.Decoder
		out  []shot
		errs error
	)
	for _, nal := range upstream.SplitAnnexB(data) {
		pics, err := d.DecodeNAL(nal)
		for _, p := range pics {
			out = append(out, upstreamShot(p))
			p.Release()
		}
		errs = errors.Join(errs, err)
	}
	for _, p := range d.Flush() {
		out = append(out, upstreamShot(p))
		p.Release()
	}
	return out, errs
}

// cannotDecode lists upstream test streams that upstream itself cannot decode, with the reason. The local copy must fail on
// each wherever it stops. Upstream is not checked for an error because its Flush drops trailing picture errors that our Flush returns.
var cannotDecode = map[string]string{
	"fuzz_bit_depth_change.h265":    "the last coding tree block is missing end_of_slice_segment_flag",
	"fuzz_dequant_qp_overflow.h265": "slice QP outside the range of 7.4.7.1",
	"fuzz_mvd_overflow.h265":        "corrupted motion vector difference desyncs the arithmetic decoder",
}

// TestTheCopiesDecodeAsTheLibraryDoes decodes every stream of upstream's test data with the copy and with upstream. The hardening
// refuses only malformed streams, so on every stream upstream decodes the two must give the same pictures, sample for sample, and
// no error.
func TestTheCopiesDecodeAsTheLibraryDoes(t *testing.T) {
	streams, err := filepath.Glob(filepath.Join(libraryFolder(t), "testdata", "*.h265"))
	if err != nil || len(streams) == 0 {
		t.Fatalf("no gen2brain/h265 test streams: %v", err)
	}
	for _, path := range streams {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)
		ours, ourErr := decodeStream(data)
		theirs, theirErr := decodeUpstream(data)
		if reason, ok := cannotDecode[name]; ok {
			if ourErr == nil {
				t.Errorf("%s (%s): the copy succeeded (upstream returned %v), want error", name, reason, theirErr)
			}
			continue
		}
		if ourErr != nil || theirErr != nil {
			t.Errorf("%s: the copy returns %v and upstream %v, want neither to fail", name, ourErr, theirErr)
			continue
		}
		if !slices.Equal(ours, theirs) {
			t.Errorf("%s: the copy decodes %d pictures and upstream %d, and they differ", name, len(ours), len(theirs))
		}
	}
}

// bitWriter writes an RBSP most significant bit first.
type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) bit(v uint64) {
	if w.n%8 == 0 {
		w.b = append(w.b, 0)
	}
	w.b[len(w.b)-1] |= byte(v&1) << (7 - w.n%8)
	w.n++
}

func (w *bitWriter) u(n int, v uint64) {
	for i := n - 1; i >= 0; i-- {
		w.bit(v >> i)
	}
}

func (w *bitWriter) ue(v uint32) {
	code := uint64(v) + 1
	n := bits.Len64(code) - 1
	w.u(n, 0)
	w.u(n+1, code)
}

func (w *bitWriter) se(v int32) {
	if v > 0 {
		w.ue(uint32(2*int64(v) - 1))
		return
	}
	w.ue(uint32(-2 * int64(v)))
}

func (w *bitWriter) flag(v bool) {
	if v {
		w.bit(1)
		return
	}
	w.bit(0)
}

// trailing writes rbsp_trailing_bits.
func (w *bitWriter) trailing() []byte {
	w.bit(1)
	for w.n%8 != 0 {
		w.bit(0)
	}
	return w.b
}

// spsShape is what a test sequence parameter set declares: 4:2:0 at eight bits, 64x64 coding tree blocks of 8x8 coding blocks and
// 4x4 to 32x32 transforms, and a POC LSB of eight bits.
type spsShape struct {
	w, h      uint32
	dpbMinus1 uint32
	hierIntra uint32
	// scalingDelta, when set, enables scaling lists predicting the first matrix with this scaling_list_pred_matrix_id_delta
	scalingDelta *uint32
	// sets are the explicitly coded short-term reference picture sets, as negative and positive picture counts
	sets [][2]uint32
	// longTerm is long_term_ref_pics_present_flag, with ltSPS candidate pictures in the parameter set
	longTerm bool
	ltSPS    uint32
}

func (o spsShape) rbsp() []byte {
	w := &bitWriter{}
	w.u(4, 0)
	w.u(3, 0)
	w.u(1, 1)
	w.u(2, 0)
	w.u(1, 0)
	w.u(5, 1)
	w.u(32, 0x60000000)
	w.u(48, 0)
	w.u(8, 93)
	w.ue(0)
	w.ue(1)
	w.ue(o.w)
	w.ue(o.h)
	w.u(1, 0)
	w.ue(0)
	w.ue(0)
	w.ue(4)
	w.u(1, 1)
	w.ue(o.dpbMinus1)
	w.ue(0)
	w.ue(0)
	w.ue(0)
	w.ue(3)
	w.ue(0)
	w.ue(3)
	w.ue(0)
	w.ue(o.hierIntra)
	w.flag(o.scalingDelta != nil)
	if o.scalingDelta != nil {
		w.u(1, 1)
		w.u(1, 0)
		w.ue(*o.scalingDelta)
	}
	w.u(3, 0)
	w.ue(uint32(len(o.sets)))
	for i, set := range o.sets {
		if i > 0 {
			w.u(1, 0)
		}
		w.ue(set[0])
		w.ue(set[1])
		for range set[0] + set[1] {
			w.ue(0)
			w.u(1, 1)
		}
	}
	w.flag(o.longTerm)
	if o.longTerm {
		w.ue(o.ltSPS)
		for range o.ltSPS {
			w.u(8, 0)
			w.u(1, 1)
		}
	}
	w.u(4, 0)
	return w.trailing()
}

// ppsShape is what a test picture parameter set declares, every flag off unless set here.
type ppsShape struct {
	initQP     int32
	cuQPDepth  *uint32
	tiles      bool
	tileCols   uint32
	tileRows   uint32
	widths     []uint32
	heights    []uint32
	wpp        bool
	weighted   bool
	mergeLevel uint32
	// rangeExt writes a pps_range_extension with these fields
	rangeExt *rangeShape
}

type rangeShape struct {
	skipSize    uint32
	chromaDepth uint32
	listLen     uint32
	cbOffset    int32
	saoScale    uint32
}

func (o ppsShape) rbsp() []byte {
	w := &bitWriter{}
	w.ue(0)
	w.ue(0)
	w.u(2, 0)
	w.u(3, 0)
	w.u(2, 0)
	w.ue(0)
	w.ue(0)
	w.se(o.initQP)
	w.u(1, 0)
	w.flag(o.rangeExt != nil)
	w.flag(o.cuQPDepth != nil)
	if o.cuQPDepth != nil {
		w.ue(*o.cuQPDepth)
	}
	w.se(0)
	w.se(0)
	w.u(1, 0)
	w.flag(o.weighted)
	w.u(2, 0)
	w.flag(o.tiles)
	w.flag(o.wpp)
	if o.tiles {
		w.ue(o.tileCols)
		w.ue(o.tileRows)
		w.flag(o.widths == nil)
		if o.widths != nil {
			for _, v := range o.widths {
				w.ue(v)
			}
			for _, v := range o.heights {
				w.ue(v)
			}
		}
		w.u(1, 0)
	}
	w.u(3, 0)
	w.u(1, 0)
	w.ue(o.mergeLevel)
	w.u(1, 0)
	w.flag(o.rangeExt != nil)
	if r := o.rangeExt; r != nil {
		w.u(1, 1)
		w.u(3, 0)
		w.u(4, 0)
		w.ue(r.skipSize)
		w.u(1, 0)
		w.u(1, 1)
		w.ue(r.chromaDepth)
		w.ue(r.listLen)
		for range min(r.listLen+1, 8) {
			w.se(r.cbOffset)
			w.se(0)
		}
		w.ue(r.saoScale)
		w.ue(0)
	}
	return w.trailing()
}

// sliceShape is what a test slice segment header declares for the first slice of a picture, followed by 16 bytes of 0xFF slice
// data. Its short-term reference picture set is coded in the header, every picture used by the current one unless unusedFirst.
type sliceShape struct {
	typ       NALType
	sliceType uint32
	neg, pos  uint32
	// unusedFirst marks the first negative picture as not used by the current picture
	unusedFirst bool
	// interDelta, when set, predicts the header's set from the parameter set's with this delta_idx_minus1
	interDelta *uint32
	// numSps, ltPics and ltLsb are the long-term pictures, written when the parameter set has long-term pictures, those coded in
	// the header with ltLsb plus their index as their LSB
	numSps uint32
	ltPics uint32
	ltLsb  uint64
	// msbCycle, when set, gives the first long-term picture a delta_poc_msb_cycle_lt
	msbCycle *uint32
	// entryPoints, when set, is num_entry_point_offsets, each of one bit
	entryPoints *uint32
	// lumaWeight, when set, is the delta_luma_weight_l0 of reference 0, for a parameter set with weighted prediction
	lumaWeight *int32
}

func (o sliceShape) nal(s spsShape, p ppsShape) NALUnit {
	w := &bitWriter{}
	w.u(1, 1)
	if o.typ.IsIRAP() {
		w.u(1, 0)
	}
	w.ue(0)
	w.ue(o.sliceType)
	if !o.typ.IsIDR() {
		w.u(8, 0)
		w.u(1, 0)
		if len(s.sets) > 0 {
			w.flag(o.interDelta != nil)
		}
		if o.interDelta != nil {
			w.ue(*o.interDelta)
		} else {
			w.ue(o.neg)
			w.ue(o.pos)
			for i := range o.neg + o.pos {
				w.ue(0)
				w.flag(!(o.unusedFirst && i == 0))
			}
		}
		if s.longTerm {
			if s.ltSPS > 0 {
				w.ue(o.numSps)
			}
			w.ue(o.ltPics)
			for i := range o.numSps + min(o.ltPics, 64) {
				if i < o.numSps {
					if s.ltSPS > 1 {
						w.u(bits.Len32(s.ltSPS-1), 0)
					}
				} else {
					w.u(8, o.ltLsb+uint64(i))
					w.u(1, 1)
				}
				w.flag(o.msbCycle != nil && i == 0)
				if o.msbCycle != nil && i == 0 {
					w.ue(*o.msbCycle)
				}
			}
		}
	}
	if o.sliceType != 2 {
		w.u(1, 0)
		if p.weighted && o.sliceType == 1 {
			w.ue(0)
			w.se(0)
			w.flag(o.lumaWeight != nil)
			w.u(1, 0)
			if o.lumaWeight != nil {
				w.se(*o.lumaWeight)
				w.se(0)
			}
		}
		w.ue(0)
	}
	w.se(0)
	if p.tiles || p.wpp {
		n := uint32(0)
		if o.entryPoints != nil {
			n = *o.entryPoints
		}
		w.ue(n)
		if n > 0 {
			w.ue(0)
			w.u(int(n), 0)
		}
	}
	rbsp := append(w.trailing(), bytes.Repeat([]byte{0xFF}, 16)...)
	nal, ok := ParseNAL(marshalNAL(o.typ, 0, 0, rbsp))
	if !ok {
		panic("the test slice does not parse as a NAL unit")
	}
	return nal
}

// parameterSets returns the SPS and PPS NAL units for the given shapes.
func parameterSets(s spsShape, p ppsShape) []NALUnit {
	var out []NALUnit
	for _, set := range []struct {
		typ  NALType
		rbsp []byte
	}{{NALSPS, s.rbsp()}, {NALPPS, p.rbsp()}} {
		nal, ok := ParseNAL(marshalNAL(set.typ, 0, 0, set.rbsp))
		if !ok {
			panic("a test parameter set does not parse as a NAL unit")
		}
		out = append(out, nal)
	}
	return out
}

// allocated returns the bytes the Go heap allocated while fn ran.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// decodeLimit is the most a test that decodes one refused slice may allocate. A 2048x2048 picture alone is six times more.
const decodeLimit = 8 << 20

// refusedSlice feeds the parameter sets to a fresh decoder, then the slice, and reports what the slice allocated and its error.
func refusedSlice(t *testing.T, s spsShape, p ppsShape, slice sliceShape) (uint64, error) {
	t.Helper()
	var d Decoder
	defer d.Reset()
	for _, nal := range parameterSets(s, p) {
		if _, err := d.DecodeNAL(nal); err != nil {
			t.Fatalf("a parameter set was refused: %v", err)
		}
	}
	nal := slice.nal(s, p)
	var err error
	n := allocated(func() { _, err = d.DecodeNAL(nal) })
	return n, err
}

// TestIRAPPicturesAreIntra decodes a CRA picture with a P slice referencing 16 negative, 16 positive, and 32 long-term
// pictures. Section 7.4.7.1 requires every IRAP slice to be an I slice, so decoding must fail before synthesizing any
// reference (otherwise 64 full 2048x2048 grey pictures would be allocated).
func TestIRAPPicturesAreIntra(t *testing.T) {
	s := spsShape{w: 2048, h: 2048, dpbMinus1: 15, longTerm: true}
	n, err := refusedSlice(t, s, ppsShape{}, sliceShape{typ: NALCra, sliceType: 1, neg: 16, pos: 16, ltPics: 32, ltLsb: 100})
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("a P slice in a CRA picture gave %v, want ErrInvalid", err)
	}
	if n > decodeLimit {
		t.Errorf("refusing it allocated %d bytes, limit %d", n, decodeLimit)
	}
}

// TestMissingReferencesStayWithinTheBuffer decodes trailing pictures at stream start so every referenced picture is
// missing. A 32-picture set exceeds the 16-picture DPB limit and fails during parsing. Five pictures under a 5-picture
// DPB (sps_max_dec_pic_buffering_minus1 = 4) parse cleanly but cannot all be created alongside the current picture, so
// decoding fails before allocating any.
func TestMissingReferencesStayWithinTheBuffer(t *testing.T) {
	n, err := refusedSlice(t, spsShape{w: 2048, h: 2048, dpbMinus1: 15, longTerm: true}, ppsShape{},
		sliceShape{typ: NALTrailR, sliceType: 1, neg: 16, pos: 16, ltPics: 32, ltLsb: 100})
	if !errors.Is(err, ErrInvalid) || n > decodeLimit {
		t.Errorf("32 short-term references gave %v and allocated %d bytes, want ErrInvalid within %d", err, n, decodeLimit)
	}

	s := spsShape{w: 2048, h: 2048, dpbMinus1: 4}
	slice := sliceShape{typ: NALTrailR, sliceType: 1, neg: 5}
	sp, err := parseSPS(s.rbsp())
	if err != nil {
		t.Fatal(err)
	}
	pp, err := parsePPS(ppsShape{}.rbsp())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseSliceHeader(slice.nal(s, ppsShape{}).RBSP, NALTrailR, sp, pp); err != nil {
		t.Fatalf("five references under a 5-picture buffer failed during parsing: %v", err)
	}
	n, err = refusedSlice(t, s, ppsShape{}, slice)
	if !errors.Is(err, ErrInvalid) || n > decodeLimit {
		t.Errorf("five missing references gave %v and allocated %d bytes, want ErrInvalid within %d", err, n, decodeLimit)
	}
}

func ptr[T any](v T) *T { return &v }

// TestCountsThatOverflowIntAreRefused parses parameter sets and slice headers with out-of-spec values.
// The first four wrap negative in 32-bit int and require unsigned bounds checks: tile counts, scaling matrix delta,
// predicted reference set delta_idx_minus1, and parallel merge level. The remaining cases check other bounded fields:
// wrapping tile sizes, init QP, QP and chroma offset depths, range extension fields, transform hierarchy depth, reference set
// sizes, wrapping long-term counts, long-term MSB cycle, entry points past CTB rows, out-of-range weights, and empty P-slice references.
func TestCountsThatOverflowIntAreRefused(t *testing.T) {
	base := spsShape{w: 256, h: 128, dpbMinus1: 4}
	if _, err := parseSPS(base.rbsp()); err != nil {
		t.Fatalf("the base sequence parameter set was refused: %v", err)
	}
	if _, err := parsePPS(ppsShape{}.rbsp()); err != nil {
		t.Fatalf("the base picture parameter set was refused: %v", err)
	}

	for _, c := range []struct {
		name string
		pps  ppsShape
		ok   bool
	}{
		{"tile columns 2^32-2", ppsShape{tiles: true, tileCols: 0xFFFFFFFE, widths: []uint32{}}, false},
		{"merge level 2^31", ppsShape{mergeLevel: 0x7FFFFFFE}, false},
		{"merge level past CtbLog2SizeY", ppsShape{mergeLevel: 5}, false},
		{"merge level at CtbLog2SizeY", ppsShape{mergeLevel: 4}, true},
		{"tile widths that wrap their sum", ppsShape{tiles: true, tileCols: 2, widths: []uint32{0xFFFFFFFE, 0}}, false},
		{"tile width of the largest picture", ppsShape{tiles: true, tileCols: 1, widths: []uint32{1024}}, false},
		{"twenty-two tile rows", ppsShape{tiles: true, tileRows: 21}, true},
		{"init QP past 51", ppsShape{initQP: 26}, false},
		{"init QP below 16 bits", ppsShape{initQP: -75}, false},
		{"init QP at the edges", ppsShape{initQP: -74}, true},
		{"QP delta depth 4", ppsShape{cuQPDepth: ptr[uint32](4)}, false},
		{"QP delta depth 3", ppsShape{cuQPDepth: ptr[uint32](3)}, true},
		{"transform skip past 32x32", ppsShape{rangeExt: &rangeShape{skipSize: 4}}, false},
		{"chroma offset depth 4", ppsShape{rangeExt: &rangeShape{chromaDepth: 4}}, false},
		{"seven chroma offsets", ppsShape{rangeExt: &rangeShape{listLen: 6}}, false},
		{"chroma offset 13", ppsShape{rangeExt: &rangeShape{cbOffset: 13}}, false},
		{"SAO offset scale 7", ppsShape{rangeExt: &rangeShape{saoScale: 7}}, false},
		{"range extension at its bounds", ppsShape{rangeExt: &rangeShape{skipSize: 3, chromaDepth: 3, listLen: 5, cbOffset: -12,
			saoScale: 6}}, true},
	} {
		if _, err := parsePPS(c.pps.rbsp()); (err == nil) != c.ok {
			t.Errorf("parsePPS with %s = %v, want success %v", c.name, err, c.ok)
		}
	}

	for _, c := range []struct {
		name string
		sps  spsShape
		ok   bool
	}{
		{"scaling matrix delta 2^31", spsShape{w: 256, h: 128, scalingDelta: ptr[uint32](0x80000000)}, false},
		{"intra hierarchy past the coding tree block", spsShape{w: 256, h: 128, hierIntra: 5}, false},
		{"intra hierarchy at the coding tree block", spsShape{w: 256, h: 128, hierIntra: 4}, true},
		{"a set of 17 pictures", spsShape{w: 256, h: 128, dpbMinus1: 15, sets: [][2]uint32{{17, 0}}}, false},
		{"a set past the buffer", spsShape{w: 256, h: 128, dpbMinus1: 4, sets: [][2]uint32{{3, 3}}}, false},
		{"a set one past the buffer, which libde265 accepts", spsShape{w: 256, h: 128, dpbMinus1: 4, sets: [][2]uint32{{3, 2}}}, true},
	} {
		if _, err := parseSPS(c.sps.rbsp()); (err == nil) != c.ok {
			t.Errorf("parseSPS with %s = %v, want success %v", c.name, err, c.ok)
		}
	}

	withSet := spsShape{w: 256, h: 128, dpbMinus1: 4, sets: [][2]uint32{{1, 0}}}
	longTerm := spsShape{w: 256, h: 128, dpbMinus1: 4, longTerm: true, ltSPS: 2}
	wpp := ppsShape{wpp: true}
	weighted := ppsShape{weighted: true}
	for _, c := range []struct {
		name  string
		sps   spsShape
		pps   ppsShape
		slice sliceShape
		ok    bool
	}{
		{"delta_idx_minus1 2^32-2", withSet, ppsShape{}, sliceShape{typ: NALTrailR, sliceType: 1, interDelta: ptr[uint32](0xFFFFFFFE)}, false},
		{"long-term counts that wrap", longTerm, ppsShape{}, sliceShape{typ: NALTrailR, sliceType: 2, numSps: 2, ltPics: 0xFFFFFFFE}, false},
		{"MSB cycle past 2^24", spsShape{w: 256, h: 128, longTerm: true}, ppsShape{},
			sliceShape{typ: NALTrailR, sliceType: 2, ltPics: 1, msbCycle: ptr[uint32](1<<24 + 1)}, false},
		{"MSB cycle at 2^24", spsShape{w: 256, h: 128, longTerm: true}, ppsShape{},
			sliceShape{typ: NALTrailR, sliceType: 2, ltPics: 1, msbCycle: ptr[uint32](1 << 24)}, true},
		{"entry points past the rows", base, wpp, sliceShape{typ: NALIdrWRadl, sliceType: 2, entryPoints: ptr[uint32](2)}, false},
		{"an entry point per row", base, wpp, sliceShape{typ: NALIdrWRadl, sliceType: 2, entryPoints: ptr[uint32](1)}, true},
		{"luma weight 128", base, weighted, sliceShape{typ: NALTrailR, sliceType: 1, neg: 1, lumaWeight: ptr[int32](128)}, false},
		{"luma weight 127", base, weighted, sliceShape{typ: NALTrailR, sliceType: 1, neg: 1, lumaWeight: ptr[int32](127)}, true},
		{"a P slice referencing nothing", base, ppsShape{}, sliceShape{typ: NALTrailR, sliceType: 1, neg: 1, unusedFirst: true}, false},
		{"a P slice in an IDR picture", base, ppsShape{}, sliceShape{typ: NALIdrWRadl, sliceType: 1}, false},
		{"a set past the buffer", base, ppsShape{}, sliceShape{typ: NALTrailR, sliceType: 1, neg: 3, pos: 3}, false},
	} {
		s, err := parseSPS(c.sps.rbsp())
		if err != nil {
			t.Fatalf("%s: the sequence parameter set was refused: %v", c.name, err)
		}
		p, err := parsePPS(c.pps.rbsp())
		if err != nil {
			t.Fatalf("%s: the picture parameter set was refused: %v", c.name, err)
		}
		if _, err := parseSliceHeader(c.slice.nal(c.sps, c.pps).RBSP, c.slice.typ, s, p); (err == nil) != c.ok {
			t.Errorf("parseSliceHeader with %s = %v, want success %v", c.name, err, c.ok)
		}
	}
}

// TestPanicsDecodingAreContained injects a picture parameter set with wrapping tile widths (bypassing parsePPS).
// Building the tile scan then indexes out of bounds on the caller's goroutine. DecodeNAL must recover the panic into
// ErrInvalid and reset the decoder so subsequent streams decode cleanly.
func TestPanicsDecodingAreContained(t *testing.T) {
	s := spsShape{w: 256, h: 128, dpbMinus1: 4}
	var d Decoder
	defer d.Reset()
	if _, err := d.DecodeNAL(parameterSets(s, ppsShape{})[0]); err != nil {
		t.Fatal(err)
	}
	d.pps[0] = &pps{
		tilesEnabled: true, numTileColumns: 3, numTileRows: 1, columnWidthMinus1: []uint32{0xFFFFFFFE, 0},
		numRefIdxL0DefaultActive: 1, numRefIdxL1DefaultActive: 1, initQP: 26, log2ParallelMergeLevel: 2,
		log2MaxTransformSkipSize: 2, scalingList: defaultScalingList(),
	}
	pics, err := d.DecodeNAL(sliceShape{typ: NALIdrWRadl, sliceType: 2}.nal(s, ppsShape{tiles: true}))
	if !errors.Is(err, ErrInvalid) || pics != nil {
		t.Fatalf("the panic gave %d pictures and %v, want ErrInvalid", len(pics), err)
	}
	if d.sps != nil || d.cur != nil || len(d.dpb) != 0 {
		t.Error("the decoder kept its state after a contained panic")
	}
	for _, nal := range parameterSets(s, ppsShape{}) {
		if _, err := d.DecodeNAL(nal); err != nil {
			t.Errorf("the decoder refused a parameter set after a contained panic: %v", err)
		}
	}
}

// TestFilterPanicsAreReported runs the loop filter goroutine over a picture it cannot filter, which panics on it. finishFilter,
// on the goroutine that owns the picture, must report ErrInvalid instead of the process ending, and start nothing after it.
func TestFilterPanicsAreReported(t *testing.T) {
	d := &ctuDecoder{s: &sps{picWidthInCtbs: 1, picHeightInCtbs: 2}, fs: &filterState{}}
	d.startFilter()
	d.ctbDone(0)
	d.ctbDone(1)
	if err := d.finishFilter(); !errors.Is(err, ErrInvalid) {
		t.Errorf("finishFilter = %v, want ErrInvalid", err)
	}
}

// TestFrameWorkerPanicsAreReported submits a slice to a frame worker with empty decoder state, triggering panics on the
// slice goroutine and worker finish path. The worker must return ErrInvalid, mark the picture corrupt, and complete
// progress so waiters never hang.
func TestFrameWorkerPanicsAreReported(t *testing.T) {
	pic := &Picture{prog: newProgress()}
	pic.refs.Store(2)
	w := &frameWorker{ctu: &ctuDecoder{}, pic: pic, done: make(chan struct{})}
	d := &Decoder{work: w}
	d.submitSlice(NALUnit{}, &sliceHeader{}, sliceRefs{}, false)
	w.finish(1)
	<-w.done
	if !errors.Is(w.err, ErrInvalid) || !pic.Corrupt {
		t.Errorf("the worker ended with %v and Corrupt %v, want ErrInvalid and a corrupt picture", w.err, pic.Corrupt)
	}
	pic.prog.waitDone()
}

// TestWavefrontPanicsAreReported decodes two wavefront rows with missing per-block tables, causing the first row to
// panic. The wave must abort, unblock the second row, and return ErrInvalid from decodeWavefront.
func TestWavefrontPanicsAreReported(t *testing.T) {
	d := &ctuDecoder{s: &sps{picWidthInCtbs: 2, picHeightInCtbs: 2, ctbLog2SizeY: 4}}
	err := d.decodeWavefront(NALUnit{RBSP: make([]byte, 8)}, &sliceHeader{}, []int{0, 0}, 0, 2)
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("decodeWavefront = %v, want ErrInvalid", err)
	}
}

// TestBandPanicsReachTheCaller runs four filter bands, one of which panics. Every band must run to its end, and the panic must
// then reach the caller of overRows as ErrInvalid rather than end the process from a band's goroutine.
func TestBandPanicsReachTheCaller(t *testing.T) {
	d := &ctuDecoder{threads: 4}
	var ran atomic.Int32
	var got any
	func() {
		defer func() { got = recover() }()
		d.overRows(4*minBandsPerWorker, func(r0, r1 int) {
			ran.Add(1)
			if r0 == 0 {
				panic("band")
			}
		})
	}()
	if got != ErrInvalid || ran.Load() != 4 {
		t.Errorf("overRows ran %d bands and raised %v, want 4 and ErrInvalid", ran.Load(), got)
	}
}

// TestTheKernelTablesMatchTheirSources holds the filter tables laid out at the kernels' width to the tables of 8.5.3.3.3, and the basis
// matrix dspInit builds for the kernels to transMatrix.
func TestTheKernelTablesMatchTheirSources(t *testing.T) {
	for i, row := range lumaFilter {
		for j, v := range row {
			if lumaFilter16[i][j] != int16(v) {
				t.Errorf("lumaFilter16[%d][%d] = %d, want %d", i, j, lumaFilter16[i][j], v)
			}
		}
	}
	for i, row := range chromaFilter {
		for j, v := range row {
			if chromaFilter16[i][j] != int16(v) {
				t.Errorf("chromaFilter16[%d][%d] = %d, want %d", i, j, chromaFilter16[i][j], v)
			}
		}
	}
	m := transMatrix32()
	for j, row := range transMatrix {
		for i, v := range row {
			if m[j][i] != int32(v) {
				t.Errorf("transMatrix32()[%d][%d] = %d, want %d", j, i, m[j][i], v)
			}
		}
	}
}

// TestSigCtxSetMatchesDerivation holds sigCtxSet, which resolves 9.3.4.2.5 once per sub-block from the lazily built tables, to the
// transcription in sigCoeffCtx for every block size, component, scan, neighbour flag pair and position.
func TestSigCtxSetMatchesDerivation(t *testing.T) {
	tab := decodingTables()
	for _, log2Size := range []int{2, 3, 4, 5} {
		n := 1 << log2Size
		for cIdx := range 3 {
			for _, scanIdx := range []int{scanDiag, scanHor, scanVer} {
				for prevCsbf := range 4 {
					for yS := 0; yS < n/4; yS++ {
						for xS := 0; xS < n/4; xS++ {
							set := newSigCtxSet(xS, yS, log2Size, cIdx, scanIdx, prevCsbf, false, tab)
							for y := range 4 {
								for x := range 4 {
									want := sigCoeffCtx(xS<<2+x, yS<<2+y, log2Size, cIdx, scanIdx, prevCsbf)
									if got := set.at(x, y); got != want {
										t.Fatalf("log2=%d cIdx=%d scan=%d csbf=%d sb=(%d,%d) at=(%d,%d): %d, want %d",
											log2Size, cIdx, scanIdx, prevCsbf, xS, yS, x, y, got, want)
									}
								}
							}
						}
					}
				}
			}
		}
	}
}
