//go:build (linux || darwin || windows) && !(nodynamic || arm || 386 || mips || mipsle || loong64 || (windows && arm64)) && !android

package heic

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"github.com/lotekrelay/icebath/v2/internal/heic/heif"
	"github.com/lotekrelay/icebath/v2/internal/heic/hevc"
)

// planes holds the decoded sample planes (Y, Cb, Cr) widened to 16 bits along with each plane's width.
// Monochrome images populate only plane 0.
type planes struct {
	pix   [3][]uint16
	width [3]int
}

// chromaSize returns the chroma plane dimensions for a w by h picture under a subsampling ratio.
func chromaSize(ratio image.YCbCrSubsampleRatio, w, h int) (int, int) {
	switch ratio {
	case image.YCbCrSubsampleRatio420:
		return (w + 1) / 2, (h + 1) / 2
	case image.YCbCrSubsampleRatio422:
		return (w + 1) / 2, h
	}
	return w, h
}

// widen copies an 8-bit plane into a 16-bit slice.
func widen(pix []uint8, stride, w, h int) []uint16 {
	out := make([]uint16, 0, w*h)
	for y := range h {
		for _, v := range pix[y*stride : y*stride+w] {
			out = append(out, uint16(v))
		}
	}
	return out
}

// goPlanes extracts untransformed sample planes from an image returned by the pure-Go decoder with ToYCbCr.
func goPlanes(t *testing.T, name string, img image.Image) planes {
	t.Helper()
	var p planes
	addYCbCr := func(m *image.YCbCr) {
		w, h := m.Rect.Dx(), m.Rect.Dy()
		cw, ch := chromaSize(m.SubsampleRatio, w, h)
		p.pix = [3][]uint16{widen(m.Y, m.YStride, w, h), widen(m.Cb, m.CStride, cw, ch), widen(m.Cr, m.CStride, cw, ch)}
		p.width = [3]int{w, cw, cw}
	}
	switch m := img.(type) {
	case *image.Gray:
		p.pix[0], p.width[0] = widen(m.Pix, m.Stride, m.Rect.Dx(), m.Rect.Dy()), m.Rect.Dx()
	case *image.YCbCr:
		addYCbCr(m)
	case *image.NYCbCrA:
		addYCbCr(&m.YCbCr)
	default:
		t.Fatalf("%s: ToYCbCr returned %T", name, img)
	}
	return p
}

// primaryItem extracts the coded data and hvcC config for a single-extent primary image item.
func primaryItem(t *testing.T, data []byte) ([]byte, *hevc.Config) {
	t.Helper()
	var meta []byte
	eachBox(data, func(typ string, payload []byte) bool {
		if typ == "meta" && len(payload) > 4 {
			meta = payload[4:]
			return false
		}
		return true
	})
	primary := -1
	eachBox(meta, func(typ string, payload []byte) bool {
		if typ == "pitm" && len(payload) >= 6 {
			primary = int(binary.BigEndian.Uint16(payload[4:]))
			return false
		}
		return true
	})
	offset, length, method, ok := ilocExtent(meta, primary)
	if !ok || method != 0 || offset+length > uint64(len(data)) {
		t.Fatalf("the primary item %d is not located in the file", primary)
	}
	config, err := hevc.ParseConfig(boxAfter(t, data, "ipco", "hvcC"))
	if err != nil {
		t.Fatal(err)
	}
	return data[offset : offset+length], config
}

// deepPlanes decodes a >8-bit still image directly with the HEVC decoder and returns its cropped sample planes.
func deepPlanes(t *testing.T, data []byte) planes {
	t.Helper()
	item, config := primaryItem(t, data)
	var d hevc.Decoder
	defer d.Reset()
	var out []*hevc.Picture
	for _, nal := range config.NALUnits {
		u, ok := hevc.ParseNAL(nal)
		if !ok {
			t.Fatal("the hvcC holds a NAL unit that does not parse")
		}
		if _, err := d.DecodeNAL(u); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range hevc.SplitHVCC(item, config.LengthSize) {
		pics, err := d.DecodeNAL(u)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, pics...)
	}
	flushed, err := d.Flush()
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, flushed...)
	if len(out) != 1 || out[0].Y16 == nil {
		t.Fatalf("the item decodes to %d pictures, want one above 8 bits", len(out))
	}
	pic := out[0]
	var p planes
	sw, sh := 1, 1
	switch pic.ChromaFormat {
	case 1:
		sw, sh = 2, 2
	case 2:
		sw = 2
	}
	for c, plane := range [][]uint16{pic.Y16, pic.Cb16, pic.Cr16} {
		x0, y0, w, h, stride := pic.CropX, pic.CropY, pic.CropW, pic.CropH, pic.StrideY
		if c > 0 {
			if pic.ChromaFormat == 0 {
				break
			}
			x0, y0, w, h, stride = x0/sw, y0/sh, (w+sw-1)/sw, (h+sh-1)/sh, pic.StrideC
		}
		for y := range h {
			p.pix[c] = append(p.pix[c], plane[(y0+y)*stride+x0:][:w]...)
		}
		p.width[c] = w
	}
	return p
}

// libheifPlanes copies planes from a libheif image matching want's layout. High-bit-depth samples use 2 bytes in native order.
func libheifPlanes(t *testing.T, img *heifImage, want planes, deep bool) planes {
	t.Helper()
	var p planes
	for c := range 3 {
		if want.pix[c] == nil {
			continue
		}
		w := want.width[c]
		h := len(want.pix[c]) / w
		var stride int
		ptr := heifImageGetPlaneReadonly(img, heifChannelY+c, &stride)
		if ptr == nil {
			t.Fatalf("libheif did not return plane %d", c)
		}
		size := 1
		if deep {
			size = 2
		}
		if stride < w*size {
			t.Fatalf("libheif's plane %d is %d bytes wide, the picture %d samples", c, stride, w)
		}
		raw := unsafe.Slice(ptr, stride*h)
		for y := range h {
			row := raw[y*stride:]
			for x := range w {
				if deep {
					p.pix[c] = append(p.pix[c], binary.NativeEndian.Uint16(row[2*x:]))
				} else {
					p.pix[c] = append(p.pix[c], uint16(row[x]))
				}
			}
		}
		p.width[c] = w
	}
	return p
}

// libheifColorspace selects the libheif colorspace and chroma matching want without color conversion.
func libheifColorspace(want planes) (int, int) {
	switch {
	case want.pix[1] == nil:
		return heifColorspaceMonochrome, heifChromaMonochrome
	case want.width[1] == want.width[0]:
		return heifColorspaceYCbCr, heifChroma444
	case len(want.pix[1])/want.width[1] == len(want.pix[0])/want.width[0]:
		return heifColorspaceYCbCr, heifChroma422
	}
	return heifColorspaceYCbCr, heifChroma420
}

// libheifStill decodes the untransformed primary image with libheif into planes matching want.
func libheifStill(t *testing.T, data []byte, want planes, deep bool) planes {
	t.Helper()
	ctx := heifContextAlloc()
	defer heifContextFree(ctx)
	if e := heifContextReadFromMemoryWithoutCopy(ctx, data); e.Code != 0 {
		t.Fatalf("libheif cannot read the file: %d", e.Code)
	}
	handle := new(heifImageHandle)
	if e := heifContextGetPrimaryImageHandle(ctx, &handle); e.Code != 0 {
		t.Fatalf("libheif did not find a primary image: %d", e.Code)
	}
	defer heifImageHandleRelease(handle)
	options := heifDecodingOptionsAlloc()
	defer heifDecodingOptionsFree(options)
	options.IgnoreTransformations = 1
	colorspace, chroma := libheifColorspace(want)
	img := new(heifImage)
	if e := heifDecodeImage(handle, &img, colorspace, chroma, options); e.Code != 0 {
		t.Fatalf("libheif cannot decode the image: %d", e.Code)
	}
	defer heifImageRelease(img)
	p := libheifPlanes(t, img, want, deep)
	runtime.KeepAlive(data)
	return p
}

// libheifFrames decodes all picture-track frames with libheif into planes matching want.
func libheifFrames(t *testing.T, data []byte, want []planes) []planes {
	t.Helper()
	ctx := heifContextAlloc()
	defer heifContextFree(ctx)
	if e := heifContextReadFromMemoryWithoutCopy(ctx, data); e.Code != 0 {
		t.Fatalf("libheif cannot read the file: %d", e.Code)
	}
	n := heifContextNumberOfSequenceTracks(ctx)
	if n <= 0 {
		t.Fatal("libheif did not find any tracks")
	}
	ids := make([]uint32, n)
	heifContextGetTrackIds(ctx, &ids[0])
	var track *heifTrack
	for _, id := range ids {
		if tr := heifContextGetTrack(ctx, id); tr != nil {
			if heifTrackGetTrackHandlerType(tr) == fourccPict && track == nil {
				track = tr
				continue
			}
			heifTrackRelease(tr)
		}
	}
	if track == nil {
		t.Fatal("libheif did not find a picture track")
	}
	defer heifTrackRelease(track)
	options := heifDecodingOptionsAlloc()
	defer heifDecodingOptionsFree(options)
	options.IgnoreTransformations = 1
	var out []planes
	for i := range want {
		colorspace, chroma := libheifColorspace(want[i])
		img := new(heifImage)
		if e := heifTrackDecodeNextImage(track, &img, colorspace, chroma, options); e.Code != 0 {
			t.Fatalf("libheif stops at frame %d: %d", i, e.Code)
		}
		out = append(out, libheifPlanes(t, img, want[i], false))
		heifImageRelease(img)
	}
	runtime.KeepAlive(data)
	return out
}

// samePlanes compares two decoded pictures sample by sample and returns the first mismatch, if any.
func samePlanes(got, want planes) error {
	for c := range 3 {
		if len(got.pix[c]) != len(want.pix[c]) || got.width[c] != want.width[c] {
			return fmt.Errorf("plane %d has %d samples (%d wide), libheif has %d samples (%d wide)", c, len(got.pix[c]), got.width[c],
				len(want.pix[c]), want.width[c])
		}
		differ := 0
		first := -1
		for i := range got.pix[c] {
			if got.pix[c][i] != want.pix[c][i] {
				differ++
				if first < 0 {
					first = i
				}
			}
		}
		if differ > 0 {
			w := got.width[c]
			return fmt.Errorf("plane %d differs in %d of %d samples, first at %d,%d: %d where libheif has %d", c, differ,
				len(got.pix[c]), first%w, first/w, got.pix[c][first], want.pix[c][first])
		}
	}
	return nil
}

// TestTheGoDecoderMatchesLibheif compares the pure-Go decoder against libheif/libde265 across every gen2brain/heic test image,
// checking that decoded bounds, frame counts, and sample planes match exactly.
func TestTheGoDecoderMatchesLibheif(t *testing.T) {
	if Dynamic() != nil {
		t.Skipf("libheif is not loaded: %v", Dynamic())
	}
	paths, err := filepath.Glob(filepath.Join(libraryFolder(t), "testdata", "*.heic"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no gen2brain/heic test images: %v", err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)

		var images [2]image.Image
		var frames [2]int
		for i, goMode := range []bool{true, false} {
			useDecoder(t, goMode)
			if images[i], err = Decode(bytes.NewReader(data)); err != nil {
				t.Fatalf("%s go=%v: %v", name, goMode, err)
			}
			all, err := DecodeAll(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("%s go=%v DecodeAll: %v", name, goMode, err)
			}
			frames[i] = len(all.Image)
		}
		if images[0].Bounds() != images[1].Bounds() || frames[0] != frames[1] {
			t.Errorf("%s: Go decodes %v and %d frames, libheif %v and %d frames", name, images[0].Bounds(), frames[0],
				images[1].Bounds(), frames[1])
		}

		if name == "anim.heic" {
			if !hasSequence {
				t.Logf("%s: libheif %d.%d does not support image sequences, skipping frame comparison", name, versionMajor, versionMinor)
				continue
			}
			all, err := heif.DecodeAll(bytes.NewReader(data), heif.Options{ToYCbCr: true})
			if err != nil {
				t.Fatal(err)
			}
			var want []planes
			for _, img := range all.Image {
				want = append(want, goPlanes(t, name, img))
			}
			for i, frame := range libheifFrames(t, data, want) {
				if err := samePlanes(want[i], frame); err != nil {
					t.Errorf("%s frame %d: %v", name, i, err)
				}
			}
			continue
		}

		img, err := heif.Decode(bytes.NewReader(data), heif.Options{ToYCbCr: true})
		if err != nil {
			t.Fatal(err)
		}
		var got planes
		deep := false
		switch img.(type) {
		case *image.NRGBA64:
			got, deep = deepPlanes(t, data), true
		default:
			got = goPlanes(t, name, img)
		}
		if err := samePlanes(got, libheifStill(t, data, got, deep)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
