package images

import (
	"bytes"
	"encoding/binary"
	"errors"
	"go/build"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/gen2brain/avif"

	"github.com/nickheyer/icebath/v2/internal/heic"
)

// allocLimit is the maximum heap allocation allowed while reading a crafted file.
const allocLimit = 64 << 20

// huge is an oversized box count far larger than the payload that follows it.
const huge = 0xFFFFFFFF

// craftSample is a single 2-byte NAL unit prefixed by its 4-byte length.
var craftSample = []byte{0, 0, 0, 2, 0x26, 0x01}

func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// isoBox wraps the joined parts as an ISOBMFF box of type typ.
func isoBox(typ string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	out := append(be32(uint32(8+len(body))), typ...)
	return append(out, body...)
}

// isoFull wraps the joined parts as an ISOBMFF full box with the given version and zero flags.
func isoFull(typ string, version byte, parts ...[]byte) []byte {
	return isoBox(typ, append([][]byte{{version, 0, 0, 0}}, parts...)...)
}

// heicSequence builds an msf1 HEIC with a single visual track containing only box(at) in stbl,
// followed by an mdat holding craftSample at file offset at.
func heicSequence(box func(at uint32) []byte) []byte {
	ftyp := isoBox("ftyp", []byte("msf1"), be32(0), []byte("msf1heic"))
	moov := func(at uint32) []byte {
		mdhd := isoFull("mdhd", 0, be32(0), be32(0), be32(1000), be32(1000), be16(0), be16(0))
		hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
		return isoBox("moov", isoBox("trak", isoBox("mdia", mdhd, hdlr, isoBox("minf", isoBox("stbl", box(at))))))
	}
	at := uint32(len(ftyp) + len(moov(0)) + 8)
	return bytes.Join([][]byte{ftyp, moov(at), isoBox("mdat", craftSample)}, nil)
}

// sampleDescription builds an stsd with a 64x48 hvc1 entry containing an hvcC that declares 0xFFFF parameter sets with only one present.
func sampleDescription() []byte {
	entry := make([]byte, 78)
	binary.BigEndian.PutUint16(entry[6:], 1)
	binary.BigEndian.PutUint16(entry[24:], 64)
	binary.BigEndian.PutUint16(entry[26:], 48)
	config := make([]byte, 23)
	config[0], config[21], config[22] = 1, 3, 1
	config = append(config, 0xa0, 0xff, 0xff, 0, 2, 0x40, 0x01)
	return isoFull("stsd", 0, be32(1), isoBox("hvc1", entry, isoBox("hvcC", config)))
}

// oversizedSequences returns crafted HEIC sequences with sample-table counts far past the end of the box.
func oversizedSequences() map[string][]byte {
	return map[string][]byte{
		"stsz uniform count": heicSequence(func(uint32) []byte { return isoFull("stsz", 0, be32(6), be32(huge)) }),
		"stsz table count":   heicSequence(func(uint32) []byte { return isoFull("stsz", 0, be32(0), be32(huge), be32(6)) }),
		"stts count":         heicSequence(func(uint32) []byte { return isoFull("stts", 0, be32(huge), be32(huge), be32(1000)) }),
		"stco count":         heicSequence(func(at uint32) []byte { return isoFull("stco", 0, be32(huge), be32(at)) }),
		"co64 count":         heicSequence(func(at uint32) []byte { return isoFull("co64", 0, be32(huge), be64(uint64(at))) }),
		"co64 offset":        heicSequence(func(uint32) []byte { return isoFull("co64", 0, be32(1), be64(^uint64(0))) }),
		"stsc count":         heicSequence(func(uint32) []byte { return isoFull("stsc", 0, be32(huge), be32(1), be32(1), be32(1)) }),
		"hvcC count":         heicSequence(func(uint32) []byte { return sampleDescription() }),
		"stz2 count":         heicSequence(func(uint32) []byte { return isoFull("stz2", 0, be32(16), be32(huge)) }),
		"stss count":         heicSequence(func(uint32) []byte { return isoFull("stss", 0, be32(huge)) }),
		"ctts count":         heicSequence(func(uint32) []byte { return isoFull("ctts", 0, be32(huge)) }),
	}
}

// emptyPitm builds a file with the given brand containing an ipco box and an empty pitm box
// that causes gen2brain/avif's parser to panic without bounds recovery.
func emptyPitm(brand string) []byte {
	ftyp := isoBox("ftyp", []byte(brand), be32(0), []byte("mif1"+brand))
	return append(ftyp, isoFull("meta", 0, isoBox("iprp", isoBox("ipco")), isoBox("pitm"))...)
}

// wrappingBox builds an AVIF with a 64-bit box size that overflows the AVIF reader's offset math.
func wrappingBox() []byte {
	ftyp := isoBox("ftyp", []byte("avif"), be32(0), []byte("mif1avif"))
	return bytes.Join([][]byte{ftyp, be32(1), []byte("free"), be64(1<<63 - 8)}, nil)
}

// allocated measures total Go heap bytes allocated while fn runs.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestSizeRefusesOversizedHEICSequences verifies that Size and Decode fail on oversized HEIC sample tables
// without allocating more than allocLimit.
func TestSizeRefusesOversizedHEICSequences(t *testing.T) {
	cases := oversizedSequences()
	// The first read loads the HEIC and AVIF decoders, which allocate once for the whole process.
	Size(cases["stsz uniform count"], "")
	for name, data := range cases {
		if mime := Sniff(data); mime != "image/heic" {
			t.Fatalf("%s: sniffed as %q, want image/heic", name, mime)
		}
		var err error
		if n := allocated(func() { _, _, err = Size(data, "") }); n > allocLimit {
			t.Errorf("%s: Size allocated %d bytes, limit %d", name, n, allocLimit)
		}
		if err == nil {
			t.Errorf("%s: Size succeeded, want error", name)
		}
		if n := allocated(func() { _, err = Decode(data, "") }); n > allocLimit {
			t.Errorf("%s: Decode allocated %d bytes, limit %d", name, n, allocLimit)
		}
		if err == nil {
			t.Errorf("%s: Decode succeeded, want error", name)
		}
	}
}

// TestSizeReportsMalformedAVIF reads containers that make the AVIF reader panic, branded AVIF and branded HEIC so the AVIF
// reader runs as the fallback, and expects errors.
func TestSizeReportsMalformedAVIF(t *testing.T) {
	if _, err := avifConfig(emptyPitm("avif")); !errors.Is(err, errMalformedAVIF) {
		t.Errorf("avifConfig on an empty pitm returned %v, want errMalformedAVIF", err)
	}
	if _, _, err := Size(emptyPitm("avif"), ""); !errors.Is(err, errMalformedAVIF) {
		t.Errorf("Size on an AVIF with an empty pitm returned %v, want errMalformedAVIF", err)
	}
	for name, data := range map[string][]byte{
		"AVIF with an empty pitm":  emptyPitm("avif"),
		"HEIC with an empty pitm":  emptyPitm("heic"),
		"AVIF with a wrapping box": wrappingBox(),
	} {
		if _, _, err := Size(data, ""); err == nil {
			t.Errorf("%s: Size succeeded, want error", name)
		}
		if _, err := Decode(data, ""); err == nil {
			t.Errorf("%s: Decode succeeded, want error", name)
		}
	}
}

// TestEmptyHEICFails reads zero bytes declared as HEIC and expects errors rather than a panic in the decoder that runs.
func TestEmptyHEICFails(t *testing.T) {
	for _, goMode := range []bool{true, false} {
		prev := heic.ForceGoMode
		heic.ForceGoMode = goMode
		if _, _, err := Size(nil, "image/heic"); err == nil {
			t.Errorf("go=%v: Size on empty HEIC succeeded, want error", goMode)
		}
		if _, err := Decode(nil, "image/heic"); err == nil {
			t.Errorf("go=%v: Decode on empty HEIC succeeded, want error", goMode)
		}
		heic.ForceGoMode = prev
	}
}

// mixedContainer builds a HEIC with an unusable primary item (unknown essential property) and a 64x48
// hvc1 sequence containing an undecodable sample. The AVIF config reader ignores the unknown property and
// reads the primary item's 100000x100000 ispe, which exceeds MaxPixels.
func mixedContainer() []byte {
	// The same length as the ftyp heicSequence lays its offsets out after.
	ftyp := isoBox("ftyp", []byte("heic"), be32(0), []byte("mif1heic"))
	hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
	ipco := isoBox("ipco", isoFull("ispe", 0, be32(100000), be32(100000)), isoBox("xxxx"))
	ipma := isoFull("ipma", 0, be32(1), be16(1), []byte{2, 0x01, 0x82})
	meta := isoFull("meta", 0, hdlr, isoFull("pitm", 0, be16(1)), isoBox("iprp", ipco, ipma))
	entry := make([]byte, 78)
	binary.BigEndian.PutUint16(entry[6:], 1)
	binary.BigEndian.PutUint16(entry[24:], 64)
	binary.BigEndian.PutUint16(entry[26:], 48)
	config := make([]byte, 23)
	config[0], config[21], config[22] = 1, 3, 1
	config = append(config, 0xa0, 0, 1, 0, 2, 0x40, 0x09)
	sequence := heicSequence(func(at uint32) []byte {
		return bytes.Join([][]byte{
			isoFull("stsd", 0, be32(1), isoBox("hvc1", entry, isoBox("hvcC", config))),
			isoFull("stsz", 0, be32(0), be32(1), be32(uint32(len(craftSample)))),
			isoFull("stco", 0, be32(1), be32(at+uint32(len(meta)))),
			isoFull("stsc", 0, be32(1), be32(1), be32(1), be32(1)),
			isoFull("stts", 0, be32(1), be32(1), be32(1000)),
		}, nil)
	})
	rest := sequence[bytes.Index(sequence, []byte("moov"))-4:]
	return bytes.Join([][]byte{ftyp, meta, rest}, nil)
}

// TestDecodeBoundsTheReaderOfItsDecoder verifies that falling back from HEIC to AVIF bounds the AVIF header
// dimensions first and returns *Bomb instead of decoding an unchecked size.
func TestDecodeBoundsTheReaderOfItsDecoder(t *testing.T) {
	data := mixedContainer()
	if mime := Sniff(data); mime != "image/heic" {
		t.Fatalf("sniffed as %q, want image/heic", mime)
	}
	for _, goMode := range []bool{true, false} {
		prev := heic.ForceGoMode
		heic.ForceGoMode = goMode
		if w, h, err := Size(data, ""); goMode && (err != nil || w != 64 || h != 48) {
			t.Errorf("go=%v: Size = %dx%d, %v, want 64x48 from the HEIC reader", goMode, w, h, err)
		}
		var bomb *Bomb
		if _, err := Decode(data, ""); !errors.As(err, &bomb) {
			t.Errorf("go=%v: Decode returned %v, want *Bomb from the AVIF size", goMode, err)
		}
		heic.ForceGoMode = prev
	}
}

// avifTestImage returns a test image of the gen2brain/avif module this package builds against, from its module directory.
func avifTestImage(t *testing.T, name string) []byte {
	t.Helper()
	pc := reflect.ValueOf(avif.Decode).Pointer()
	file, _ := runtime.FuncForPC(pc).FileLine(pc)
	if file == "" {
		t.Fatal("cannot locate the gen2brain/avif source file for Decode")
	}
	if !filepath.IsAbs(file) {
		cache := os.Getenv("GOMODCACHE")
		if cache == "" {
			cache = filepath.Join(filepath.SplitList(build.Default.GOPATH)[0], "pkg", "mod")
		}
		file = filepath.Join(cache, filepath.FromSlash(file))
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestDecodedSizeStaysWithinTheBoundedSize decodes gen2brain/avif's 512x512 test8.avif with its ispe changed to 16x16. Decode
// bounds the 16x16 its reader reports, so it must refuse an image that decodes larger than that, rather than return a size
// nothing checked.
func TestDecodedSizeStaysWithinTheBoundedSize(t *testing.T) {
	data := bytes.Clone(avifTestImage(t, "test8.avif"))
	at := bytes.Index(data, []byte("ispe"))
	if at < 0 {
		t.Fatal("test8.avif has no ispe")
	}
	copy(data[at+8:], append(be32(16), be32(16)...))
	if w, h, err := Size(data, "image/avif"); err != nil || w != 16 || h != 16 {
		t.Fatalf("Size = %dx%d, %v, want the 16x16 ispe", w, h, err)
	}
	if img, err := Decode(data, "image/avif"); err == nil {
		t.Errorf("Decode returned %v for an image whose header declares 16x16", img.Bounds())
	}
}
