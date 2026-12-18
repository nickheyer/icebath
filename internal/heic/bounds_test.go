package heic

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"testing"
)

// allocLimit caps how much Go heap memory one call may allocate while reading a crafted file.
const allocLimit = 64 << 20

// huge is the count the crafted boxes declare, far past the bytes that follow it.
const huge = 0xFFFFFFFF

const (
	craftWidth  = 64
	craftHeight = 48
)

// craftSample is the one sample of a crafted sequence: a 2-byte NAL unit after its 4-byte length.
var craftSample = []byte{0, 0, 0, 2, 0x26, 0x01}

// craftVPS is a crafted parameter set NAL unit: a VPS header with nuh_layer_id 1, which the HEVC decoder skips,
// so the Go decoder reads past the configuration into each crafted sequence's sample table.
var craftVPS = []byte{0x40, 0x09}

func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// isoBox frames the joined parts as an ISOBMFF box of type typ.
func isoBox(typ string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	out := append(be32(uint32(8+len(body))), typ...)
	return append(out, body...)
}

// isoFull frames the joined parts as an ISOBMFF full box of type typ with the given version and no flags.
func isoFull(typ string, version byte, parts ...[]byte) []byte {
	return isoBox(typ, append([][]byte{{version, 0, 0, 0}}, parts...)...)
}

// hevcConfig returns an hvcC payload with 4-byte NAL lengths and one parameter set array that declares count NAL units and
// holds nalus.
func hevcConfig(count uint16, nalus ...[]byte) []byte {
	out := make([]byte, 23)
	out[0] = 1
	out[21] = 3
	out[22] = 1
	out = append(out, 0xa0)
	out = append(out, be16(count)...)
	for _, n := range nalus {
		out = append(out, be16(uint16(len(n)))...)
		out = append(out, n...)
	}
	return out
}

// sampleDescription returns an stsd holding one hvc1 sample entry of craftWidth by craftHeight with config as its hvcC.
func sampleDescription(config []byte) []byte {
	entry := make([]byte, 78)
	binary.BigEndian.PutUint16(entry[6:], 1)
	binary.BigEndian.PutUint16(entry[24:], craftWidth)
	binary.BigEndian.PutUint16(entry[26:], craftHeight)
	return isoFull("stsd", 0, be32(1), isoBox("hvc1", entry, isoBox("hvcC", config)))
}

// sampleTable builds an stbl for craftSample at offset at (stsd, stsz, stco, stsc, stts),
// replacing any box type listed in swap and appending extra boxes.
func sampleTable(at uint32, swap map[string][]byte, extra ...[]byte) []byte {
	var out []byte
	for _, b := range [][]byte{
		sampleDescription(hevcConfig(1, craftVPS)),
		isoFull("stsz", 0, be32(0), be32(1), be32(uint32(len(craftSample)))),
		isoFull("stco", 0, be32(1), be32(at)),
		isoFull("stsc", 0, be32(1), be32(1), be32(1), be32(1)),
		isoFull("stts", 0, be32(1), be32(1), be32(1000)),
	} {
		if repl, ok := swap[string(b[4:8])]; ok {
			b = repl
		}
		out = append(out, b...)
	}
	return append(out, bytes.Join(extra, nil)...)
}

// visualTrack builds a pict trak containing an stbl with the given child boxes.
func visualTrack(stbl ...[]byte) []byte {
	mdhd := isoFull("mdhd", 0, be32(0), be32(0), be32(1000), be32(1000), be16(0), be16(0))
	hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
	return isoBox("trak", isoBox("mdia", mdhd, hdlr, isoBox("minf", isoBox("stbl", stbl...))))
}

// sequenceFile builds an msf1 HEIC containing the tracks from tracks and an mdat holding craftSample.
// tracks receives the file offset of craftSample and must produce fixed-length output regardless of offset.
func sequenceFile(tracks func(at uint32) [][]byte) []byte {
	return sequenceWith(craftSample, tracks)
}

// sequenceWith builds an msf1 HEIC containing the tracks from tracks and an mdat holding media.
// tracks receives the file offset of media and must produce fixed-length output regardless of offset.
func sequenceWith(media []byte, tracks func(at uint32) [][]byte) []byte {
	ftyp := isoBox("ftyp", []byte("msf1"), be32(0), []byte("msf1heic"))
	at := uint32(len(ftyp) + len(isoBox("moov", tracks(0)...)) + 8)
	return bytes.Join([][]byte{ftyp, isoBox("moov", tracks(at)...), isoBox("mdat", media)}, nil)
}

// oneTrack builds a single-track msf1 HEIC sequence using the stbl returned by stbl.
func oneTrack(stbl func(at uint32) []byte) []byte {
	return sequenceFile(func(at uint32) [][]byte { return [][]byte{visualTrack(stbl(at))} })
}

// sequenceCase pairs a crafted sequence with the expected parseSequence result.
type sequenceCase struct {
	name   string
	file   []byte
	parses bool
}

// sequenceCases returns crafted sequences with oversized sample-table counts and sizes,
// each tested both inside a complete sample table and standalone.
func sequenceCases() []sequenceCase {
	swaps := []struct {
		name   string
		kind   string
		box    func(at uint32) []byte
		parses bool
	}{
		{"stsz uniform count", "stsz", func(uint32) []byte { return isoFull("stsz", 0, be32(6), be32(huge)) }, false},
		{"stsz table count", "stsz", func(uint32) []byte { return isoFull("stsz", 0, be32(0), be32(huge), be32(6)) }, true},
		{"stts count", "stts", func(uint32) []byte { return isoFull("stts", 0, be32(huge), be32(huge), be32(1000)) }, true},
		{"stco count", "stco", func(at uint32) []byte { return isoFull("stco", 0, be32(huge), be32(at)) }, true},
		{"co64 count", "stco", func(at uint32) []byte { return isoFull("co64", 0, be32(huge), be64(uint64(at))) }, true},
		{"co64 offset", "stco", func(uint32) []byte { return isoFull("co64", 0, be32(1), be64(^uint64(0))) }, false},
		{"stsc count", "stsc", func(uint32) []byte { return isoFull("stsc", 0, be32(huge), be32(1), be32(1), be32(1)) }, true},
		{"hvcC count", "stsd", func(uint32) []byte { return sampleDescription(hevcConfig(0xFFFF, craftVPS)) }, false},
	}
	extras := []struct {
		name string
		box  []byte
	}{
		{"stz2 count", isoFull("stz2", 0, be32(16), be32(huge))},
		{"stss count", isoFull("stss", 0, be32(huge))},
		{"ctts count", isoFull("ctts", 0, be32(huge))},
	}

	var cases []sequenceCase
	for _, s := range swaps {
		cases = append(cases,
			sequenceCase{s.name, oneTrack(func(at uint32) []byte { return sampleTable(at, map[string][]byte{s.kind: s.box(at)}) }), s.parses},
			sequenceCase{s.name + " alone", oneTrack(s.box), false})
	}
	for _, e := range extras {
		cases = append(cases,
			sequenceCase{e.name, oneTrack(func(at uint32) []byte { return sampleTable(at, nil, e.box) }), true},
			sequenceCase{e.name + " alone", oneTrack(func(uint32) []byte { return e.box }), false})
	}

	full := isoFull("stsz", 0, be32(6), be32(maxSeqSamples))
	cases = append(cases, sequenceCase{"repeated stsz", oneTrack(func(at uint32) []byte {
		return sampleTable(at, map[string][]byte{"stsz": full}, bytes.Repeat(full, 4000))
	}), true})

	cases = append(cases, sequenceCase{"many visual tracks", sequenceFile(func(at uint32) [][]byte {
		var traks [][]byte
		for range 2000 {
			traks = append(traks, visualTrack(full))
		}
		return append(traks, visualTrack(sampleTable(at, nil)))
	}), false})

	cases = append(cases, sequenceCase{"overlapping samples", overlappingSamples(), true})

	return cases
}

// overlappingSamples builds a sequence of 16384 samples all pointing to one 60 KiB NAL unit in mdat.
// The NAL unit is an IDR slice on layer 1 with first_slice_segment_in_pic_flag set, which the decoder skips.
// Using an explicit size table forces a reader without a read budget to copy 960 MiB from a ~190 KiB file.
func overlappingSamples() []byte {
	const chunks, size = 16384, 60 << 10
	nal := make([]byte, size)
	binary.BigEndian.PutUint32(nal, size-4)
	copy(nal[4:], []byte{0x26, 0x09, 0x80})
	return sequenceWith(nal, func(at uint32) [][]byte {
		return [][]byte{visualTrack(sampleTable(at, map[string][]byte{
			"stsz": isoFull("stsz", 0, be32(0), be32(chunks), bytes.Repeat(be32(size), chunks)),
			"stco": isoFull("stco", 0, be32(chunks), bytes.Repeat(be32(at), chunks)),
		}))}
	})
}

// metaCase pairs a label with a crafted still image containing an Exif item.
type metaCase struct {
	name string
	file []byte
}

// exifItem is a crafted Exif item with TIFF offset 0 and a single orientation=6 IFD entry.
var exifItem = append(be32(0), exifTIFF(1, ifdEntry(0x0112, 3, 1, 6<<16))...)

// exifTIFF returns a big-endian TIFF with one IFD that declares count entries and holds entries.
func exifTIFF(count uint16, entries ...[]byte) []byte {
	out := append([]byte("MM\x00\x2a"), be32(8)...)
	out = append(out, be16(count)...)
	out = append(out, bytes.Join(entries, nil)...)
	return append(out, be32(0)...)
}

// ifdEntry returns one TIFF IFD entry.
func ifdEntry(tag, typ uint16, count, value uint32) []byte {
	return bytes.Join([][]byte{be16(tag), be16(typ), be32(count), be32(value)}, nil)
}

// exifInfe is the iinf entry for Exif item 1.
var exifInfe = isoFull("infe", 2, be16(1), be16(0), []byte("Exif"), []byte{0})

// idatLocation builds a version-1 iloc placing item 1 at offset 0 of idat with the given length.
func idatLocation(length uint32) []byte {
	return isoFull("iloc", 1, []byte{0x44, 0x00}, be16(1), be16(1), be16(1), be16(0), be16(1), be32(0), be32(length))
}

// exifFile builds a HEIC with a meta box containing iinf, iloc, an idat holding item, and extra boxes.
func exifFile(iinf, iloc, item []byte, extra ...[]byte) []byte {
	ftyp := isoBox("ftyp", []byte("heic"), be32(0), []byte("mif1heic"))
	hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
	meta := isoFull("meta", 0, append([][]byte{hdlr, iinf, iloc, isoBox("idat", item)}, extra...)...)
	return append(ftyp, meta...)
}

// metaCases returns crafted still images with oversized meta, iinf, iloc, and Exif counts and sizes.
func metaCases() []metaCase {
	iinf := isoFull("iinf", 0, be16(1), exifInfe)
	located := idatLocation(uint32(len(exifItem)))
	ftyp := isoBox("ftyp", []byte("heic"), be32(0), []byte("mif1heic"))

	var unmatched [][]byte
	for range 4096 {
		unmatched = append(unmatched, be16(2), be16(0), be16(0), be16(0xFFFF))
	}
	empty := isoFull("iloc", 1, []byte{0x00, 0x00}, be16(4097), bytes.Join(unmatched, nil), be16(1), be16(1), be16(0), be16(1))

	return []metaCase{
		{"iinf count", exifFile(isoFull("iinf", 1, be32(huge), exifInfe), located, exifItem)},
		{"iloc item count", exifFile(iinf, isoFull("iloc", 2, []byte{0x44, 0x00}, be32(huge), be32(1), be16(1), be16(0), be16(1), be32(0),
			be32(uint32(len(exifItem)))), exifItem)},
		{"iloc extent count", exifFile(iinf, isoFull("iloc", 1, []byte{0x44, 0x00}, be16(1), be16(1), be16(1), be16(0), be16(0xFFFF), be32(0),
			be32(uint32(len(exifItem)))), exifItem)},
		{"iloc empty extents", exifFile(iinf, empty, exifItem)},
		{"iloc extent length", exifFile(iinf, isoFull("iloc", 1, []byte{0x44, 0x00}, be16(1), be16(1), be16(0), be16(0), be16(1), be32(huge),
			be32(huge)), exifItem)},
		{"idat extent length", exifFile(iinf, idatLocation(huge), exifItem)},
		{"meta size", bytes.Join([][]byte{ftyp, be32(huge - 8), []byte("meta\x00\x00\x00\x00")}, nil)},
		{"meta largesize", bytes.Join([][]byte{ftyp, be32(1), []byte("meta"), be64(1 << 62)}, nil)},
		{"tiff offset", exifFile(iinf, located, append(be32(huge), exifItem[4:]...))},
		{"ifd entry count", exifFile(iinf, located, append(be32(0), exifTIFF(0xFFFF, ifdEntry(0x0112, 3, 1, 6<<16))...))},
		{"ifd string count", exifFile(iinf, located, append(be32(0), exifTIFF(1, ifdEntry(0x010F, 2, huge, 8))...))},
		{"item properties", exifFile(iinf, located, exifItem, isoFull("pitm", 0), isoBox("iprp", isoBox("ipco"), isoFull("ipma", 0, be32(huge))),
			isoFull("iref", 0, isoBox("dimg", be16(1), be16(0xFFFF))))},
		{"ifd repeated strings", repeatedStrings()},
		{"iloc overlapping extents", overlappingExtents()},
	}
}

// repeatedStrings builds a HEIC with 65535 duplicate Make entries in its Exif IFD pointing to one 1 MiB ASCII run.
func repeatedStrings() []byte {
	const entries, run = 0xFFFF, 1 << 20
	at := uint32(8 + 2 + entries*12 + 4)
	tiff := exifTIFF(entries, bytes.Repeat(ifdEntry(0x010F, 2, huge, at), entries))
	item := bytes.Join([][]byte{be32(0), tiff, bytes.Repeat([]byte("A"), run)}, nil)
	return exifFile(isoFull("iinf", 0, be16(1), exifInfe), idatLocation(uint32(len(item))), item)
}

// overlappingExtents builds a HEIC with a primary hvc1 item split into 8192 extents that each reference the whole file.
func overlappingExtents() []byte {
	const extents = 8192
	iinf := isoFull("iinf", 0, be16(1), isoFull("infe", 2, be16(1), be16(0), []byte("hvc1"), []byte{0}))
	iloc := isoFull("iloc", 1, []byte{0x44, 0x00}, be16(1), be16(1), be16(0), be16(0), be16(extents),
		bytes.Repeat(be64(0), extents))
	ipco := isoBox("ipco", isoBox("hvcC", hevcConfig(1, craftVPS)), isoFull("ispe", 0, be32(craftWidth), be32(craftHeight)))
	iprp := isoBox("iprp", ipco, isoFull("ipma", 0, be32(1), be16(1), []byte{2, 1, 2}))
	return exifFile(iinf, iloc, exifItem, isoFull("pitm", 0, be16(1)), iprp)
}

// allocated returns the bytes the Go heap allocated while fn ran.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// decoderModes lists the ForceGoMode settings to read with: the Go decoder, and libheif as well when it loaded.
func decoderModes() []bool {
	if Dynamic() == nil {
		return []bool{true, false}
	}
	return []bool{true}
}

// useDecoder sets ForceGoMode for the rest of the test.
func useDecoder(t *testing.T, goMode bool) {
	t.Helper()
	prev := ForceGoMode
	ForceGoMode = goMode
	t.Cleanup(func() { ForceGoMode = prev })
}

// readers are the entry points that read a whole crafted file.
var readers = []struct {
	name string
	read func(io.Reader) error
}{
	{"DecodeConfig", func(r io.Reader) error { _, err := DecodeConfig(r); return err }},
	{"Decode", func(r io.Reader) error { _, err := Decode(r); return err }},
	{"DecodeAll", func(r io.Reader) error { _, err := DecodeAll(r); return err }},
}

// TestTheCraftedSequenceIsASequence verifies the crafted sequence parses into its one sample under an hvcC with a parameter set,
// and that every decoder describes it, so the oversized boxes swapped into it are read by the same parsers.
func TestTheCraftedSequenceIsASequence(t *testing.T) {
	file := oneTrack(func(at uint32) []byte { return sampleTable(at, nil) })
	info, ok := parseSequence(file)
	if !ok {
		t.Fatal("the crafted sequence does not parse")
	}
	at := int64(len(file) - len(craftSample))
	if info.width != craftWidth || info.height != craftHeight {
		t.Errorf("size is %dx%d, want %dx%d", info.width, info.height, craftWidth, craftHeight)
	}
	if len(info.samples) != 1 || info.samples[0] != (seqSample{offset: at, size: int64(len(craftSample))}) {
		t.Errorf("samples = %v, want [{offset:%d size:%d}]", info.samples, at, len(craftSample))
	}
	if !info.configured {
		t.Error("the hvcC parameter set was not found")
	}
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		cfg, err := DecodeConfig(bytes.NewReader(file))
		if err != nil || cfg.Width != craftWidth || cfg.Height != craftHeight {
			t.Errorf("go=%v: DecodeConfig = %dx%d, %v, want %dx%d", goMode, cfg.Width, cfg.Height, err, craftWidth, craftHeight)
		}
	}
}

// TestTheCraftedExifIsRead verifies the crafted Exif item is found through iinf and iloc, so the oversized structures swapped
// into it are read by the same parser.
func TestTheCraftedExifIsRead(t *testing.T) {
	file := exifFile(isoFull("iinf", 0, be16(1), exifInfe), idatLocation(uint32(len(exifItem))), exifItem)
	exif, err := DecodeExif(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	if exif.Orientation != 6 {
		t.Errorf("Orientation = %d, want 6", exif.Orientation)
	}
}

// TestCraftedCountsStayWithinTheirBoxes verifies that crafted sequences with oversized box counts stay within allocLimit
// under both the pure-Go decoder and libheif.
func TestCraftedCountsStayWithinTheirBoxes(t *testing.T) {
	warm := oneTrack(func(at uint32) []byte { return sampleTable(at, nil) })
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		for _, r := range readers {
			r.read(bytes.NewReader(warm))
		}
		for _, c := range sequenceCases() {
			if _, ok := parseSequence(c.file); ok != c.parses {
				t.Errorf("%s: parseSequence reports %v, want %v", c.name, ok, c.parses)
			}
			for _, r := range readers {
				if n := allocated(func() { r.read(bytes.NewReader(c.file)) }); n > allocLimit {
					t.Errorf("%s: %s with go=%v allocated %d bytes, limit %d", c.name, r.name, goMode, n, allocLimit)
				}
			}
		}
	}
}

// TestCraftedExifStaysWithinItsBoxes verifies that crafted still images with oversized meta, item, and Exif counts
// stay within allocLimit across DecodeExif and all decoders.
func TestCraftedExifStaysWithinItsBoxes(t *testing.T) {
	for _, c := range metaCases() {
		if n := allocated(func() { DecodeExif(bytes.NewReader(c.file)) }); n > allocLimit {
			t.Errorf("%s: DecodeExif allocated %d bytes, limit %d", c.name, n, allocLimit)
		}
	}
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		for _, c := range metaCases() {
			for _, r := range readers {
				if n := allocated(func() { r.read(bytes.NewReader(c.file)) }); n > allocLimit {
					t.Errorf("%s: %s with go=%v allocated %d bytes, limit %d", c.name, r.name, goMode, n, allocLimit)
				}
			}
		}
	}
}

// TestRepeatedExifTagsAreReadOnce verifies that only the first IFD entry for a given tag is read.
func TestRepeatedExifTagsAreReadOnce(t *testing.T) {
	tiff := exifTIFF(2, ifdEntry(0x0112, 3, 1, 6<<16), ifdEntry(0x0112, 3, 1, 3<<16))
	file := exifFile(isoFull("iinf", 0, be16(1), exifInfe), idatLocation(uint32(4+len(tiff))), append(be32(0), tiff...))
	exif, err := DecodeExif(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	if exif.Orientation != 6 {
		t.Errorf("Orientation = %d, want 6 from the first entry", exif.Orientation)
	}
}

// TestEmptyInputFails reads zero bytes with every reader and decoder and expects an error rather than a panic.
func TestEmptyInputFails(t *testing.T) {
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		for _, r := range readers {
			if err := r.read(bytes.NewReader(nil)); err == nil {
				t.Errorf("%s with go=%v read empty input without an error", r.name, goMode)
			}
		}
	}
}

// TestStscRunsOnlyIncrease verifies that parseStsc stops at the first entry where first_chunk does not increase.
func TestStscRunsOnlyIncrease(t *testing.T) {
	box := isoFull("stsc", 0, be32(3), be32(1), be32(2), be32(1), be32(1), be32(3), be32(1), be32(2), be32(4), be32(1))
	if got := parseStsc(box[8:]); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Errorf("parseStsc = %v, want [1 2]", got)
	}
}

// TestOverlappingSamplesAreReadOnce verifies that the Go decoder stops reading overlapping samples once it hits the read budget.
func TestOverlappingSamplesAreReadOnce(t *testing.T) {
	const limit = 16 << 20
	file := overlappingSamples()
	useDecoder(t, true)
	for _, r := range readers[1:] {
		var err error
		n := allocated(func() { err = r.read(bytes.NewReader(file)) })
		if err == nil {
			t.Errorf("%s read 16384 overlapping samples without an error", r.name)
		}
		if n > limit {
			t.Errorf("%s allocated %d bytes reading a %d byte file, limit %d", r.name, n, len(file), limit)
		}
	}
}

// TestDeclaredBoxSizesCostOnlyTheirBytes verifies that truncated 64 MiB meta and moov box headers allocate only for actual bytes read.
func TestDeclaredBoxSizesCostOnlyTheirBytes(t *testing.T) {
	const declared, limit = 64<<20 + 8, 4 << 20
	ftyp := isoBox("ftyp", []byte("heic"), be32(0), []byte("mif1heic"))
	hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
	files := map[string][]byte{
		"meta": bytes.Join([][]byte{ftyp, be32(declared), []byte("meta")}, nil),
		"moov": bytes.Join([][]byte{ftyp, isoFull("meta", 0, hdlr), be32(declared), []byte("moov")}, nil),
	}
	for _, goMode := range decoderModes() {
		useDecoder(t, goMode)
		for name, file := range files {
			for _, r := range readers[:2] {
				var err error
				if n := allocated(func() { err = r.read(bytes.NewReader(file)) }); n > limit {
					t.Errorf("%s with go=%v: %s allocated %d bytes, limit %d", name, goMode, r.name, n, limit)
				}
				if err == nil {
					t.Errorf("%s with go=%v: %s read a box that is not there", name, goMode, r.name)
				}
			}
		}
	}
}

// TestOversizedMetaLargesizeIsRefused verifies that a 64-bit meta box largesize past math.MaxInt64
// or smaller than its 16-byte header is rejected across DecodeConfig, Decode, DecodeAll, and DecodeExif.
func TestOversizedMetaLargesizeIsRefused(t *testing.T) {
	ftyp := isoBox("ftyp", []byte("heic"), be32(0), []byte("mif1heic"))
	hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
	pitm := isoFull("pitm", 0, be16(2))
	iinf := isoFull("iinf", 0, be16(2), exifInfe, isoFull("infe", 2, be16(2), be16(0), []byte("hvc1"), []byte{0}))
	iloc := idatLocation(uint32(len(exifItem)))
	ipco := isoBox("ipco", isoFull("ispe", 0, be32(craftWidth), be32(craftHeight)))
	ipma := isoFull("ipma", 0, be32(1), be16(2), []byte{1, 1})
	meta := isoFull("meta", 0, hdlr, pitm, iinf, iloc, isoBox("idat", exifItem), isoBox("iprp", ipco, ipma))

	valid := bytes.Join([][]byte{ftyp, meta}, nil)
	if exif, err := DecodeExif(bytes.NewReader(valid)); err != nil || exif.Orientation != 6 {
		t.Fatalf("valid baseline DecodeExif = %+v, %v, want Orientation 6", exif, err)
	}
	useDecoder(t, true)
	if cfg, err := DecodeConfig(bytes.NewReader(valid)); err != nil || cfg.Width != craftWidth || cfg.Height != craftHeight {
		t.Fatalf("valid baseline DecodeConfig = %dx%d, %v, want %dx%d", cfg.Width, cfg.Height, err, craftWidth, craftHeight)
	}

	cases := []struct {
		name string
		size uint64
	}{
		{"past int64 max", 0x8000000000000010},
		{"uint64 max", 0xFFFFFFFFFFFFFFFF},
		{"smaller than header", 15},
	}
	for _, c := range cases {
		stream := bytes.Join([][]byte{ftyp, be32(1), []byte("meta"), be64(c.size), meta[8:]}, nil)
		var exifErr error
		if n := allocated(func() { _, exifErr = DecodeExif(bytes.NewReader(stream)) }); n > allocLimit {
			t.Errorf("%s: DecodeExif allocated %d bytes, limit %d", c.name, n, allocLimit)
		}
		if exifErr == nil {
			t.Errorf("%s: DecodeExif succeeded on an invalid meta largesize", c.name)
		}
		for _, goMode := range decoderModes() {
			useDecoder(t, goMode)
			for _, r := range readers {
				var err error
				if n := allocated(func() { err = r.read(bytes.NewReader(stream)) }); n > allocLimit {
					t.Errorf("%s: %s with go=%v allocated %d bytes, limit %d", c.name, r.name, goMode, n, allocLimit)
				}
				if err == nil {
					t.Errorf("%s: %s with go=%v succeeded on an invalid meta largesize", c.name, r.name, goMode)
				}
			}
		}
	}
}

// A panic inside the Go decoder is recovered into the one malformed-input error, which wraps ErrDecode.
func TestPanicsInTheGoDecoderBecomeDecodeErrors(t *testing.T) {
	read := func() (err error) {
		defer contained(&err)
		panic("broken stream")
	}
	err := read()
	if !errors.Is(err, ErrDecode) || err != errMalformed() || err.Error() != "heic: decode failed: HEVC decoder failed on malformed input" {
		t.Errorf("contained gave %v, want the malformed-input error wrapping ErrDecode", err)
	}
	if again := read(); again != err {
		t.Errorf("a second recovered panic gave %v, want the same error %v", again, err)
	}
}
