package images

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"math/bits"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/heic/heif"
)

// oriented returns gen2brain/avif's 512x512 test8.avif with its 19-byte colr property replaced by a
// 9-byte transformative property (irot or imir) plus a 10-byte free box, updating ipma indices to match.
func oriented(t *testing.T, kind string, value byte) []byte {
	t.Helper()
	data := bytes.Clone(avifTestImage(t, "test8.avif"))
	at := bytes.Index(data, []byte("colr")) - 4
	if at < 0 || binary.BigEndian.Uint32(data[at:]) != 19 {
		t.Fatal("test8.avif has no 19-byte colr box")
	}
	copy(data[at:], bytes.Join([][]byte{be32(9), []byte(kind), {value}, be32(10), []byte("free"), {0, 0}}, nil))
	ipma := bytes.Index(data, []byte("ipma"))
	associations := data[ipma+15 : ipma+19]
	if !bytes.Equal(associations, []byte{0x81, 0x82, 0x03, 0x84}) {
		t.Fatalf("test8.avif associates %x with its item, want colr, av1C, ispe and pixi", associations)
	}
	copy(associations, []byte{0x81, 0x83, 0x04, 0x85})
	return data
}

// TestAVIFIsShownTheWayItsItemSays verifies that Size and Decode apply primary-item irot and imir
// transforms consistently with HEIC.
func TestAVIFIsShownTheWayItsItemSays(t *testing.T) {
	rot := avifTestImage(t, "test_rot.avif")
	if w, h, err := Size(rot, ""); err != nil || w != 480 || h != 640 {
		t.Errorf("Size(test_rot.avif) = %dx%d, %v, want 480x640", w, h, err)
	}
	if img, err := Decode(rot, ""); err != nil || img.Bounds().Dx() != 480 || img.Bounds().Dy() != 640 {
		t.Errorf("Decode(test_rot.avif) = %v, %v, want a 480x640 image", boundsOf(img), err)
	}
	ref, err := Decode(oriented(t, "irot", 0), "")
	if err != nil || ref.Bounds() != image.Rect(0, 0, 512, 512) {
		t.Fatalf("unturned Decode = %v, %v, want 512x512", boundsOf(ref), err)
	}
	const n = 512
	for _, c := range []struct {
		kind  string
		value byte
		// to maps a source pixel coordinate (x, y) to its transformed destination.
		to func(x, y int) (int, int)
	}{
		{"irot", 1, func(x, y int) (int, int) { return y, n - 1 - x }},
		{"imir", 0, func(x, y int) (int, int) { return x, n - 1 - y }},
		{"imir", 1, func(x, y int) (int, int) { return n - 1 - x, y }},
	} {
		data := oriented(t, c.kind, c.value)
		if w, h, err := Size(data, ""); err != nil || w != n || h != n {
			t.Errorf("%s %d: Size = %dx%d, %v, want %dx%d", c.kind, c.value, w, h, err, n, n)
		}
		img, err := Decode(data, "")
		if err != nil || img.Bounds() != ref.Bounds() {
			t.Fatalf("%s %d: Decode = %v, %v, want a %dx%d image", c.kind, c.value, boundsOf(img), err, n, n)
		}
		moved, wrong := false, 0
		for y := range n {
			for x := range n {
				tx, ty := c.to(x, y)
				moved = moved || ref.At(x, y) != ref.At(tx, ty)
				if img.At(tx, ty) != ref.At(x, y) {
					wrong++
				}
			}
		}
		if !moved {
			t.Fatalf("%s %d: test8.avif looks unchanged after transform", c.kind, c.value)
		}
		if wrong > 0 {
			t.Errorf("%s %d: %d pixels landed at wrong coordinates", c.kind, c.value, wrong)
		}
	}
}

// TestTurnedAVIFOverTheBoundIsRefusedBeforeDecoding mutates test_rot.avif's ispe to 20000x10000
// and verifies that Size reports 10000x20000 and Decode rejects it with *Bomb within allocLimit.
func TestTurnedAVIFOverTheBoundIsRefusedBeforeDecoding(t *testing.T) {
	data := bytes.Clone(avifTestImage(t, "test_rot.avif"))
	at := bytes.Index(data, []byte("ispe"))
	if at < 0 {
		t.Fatal("test_rot.avif has no ispe")
	}
	copy(data[at+8:], append(be32(20000), be32(10000)...))
	// Warm up the AVIF decoder so one-time initialization allocations are not counted.
	Decode(avifTestImage(t, "test_rot.avif"), "")
	if w, h, err := Size(data, ""); err != nil || w != 10000 || h != 20000 {
		t.Errorf("Size = %dx%d, %v, want 10000x20000", w, h, err)
	}
	var bomb *Bomb
	var err error
	if n := allocated(func() { _, err = Decode(data, "") }); n > allocLimit {
		t.Errorf("Decode allocated %d bytes, limit %d", n, allocLimit)
	}
	if !errors.As(err, &bomb) {
		t.Errorf("Decode returned %v, want *Bomb", err)
	}
}

// TestValidAVIFTestdataDecodes verifies that all valid gen2brain/avif test images (8-bit, 10-bit,
// Exif, rotated, and animated sequence) pass AV1 validation and decode to their expected dimensions.
func TestValidAVIFTestdataDecodes(t *testing.T) {
	for _, c := range []struct {
		name string
		w, h int
	}{
		{"test8.avif", 512, 512},
		{"test10.avif", 512, 512},
		{"test_exif.avif", 480, 640},
		{"test_rot.avif", 480, 640},
		{"test.avifs", 500, 360},
	} {
		data := avifTestImage(t, c.name)
		if w, h, err := Size(data, ""); err != nil || w != c.w || h != c.h {
			t.Errorf("%s: Size = %dx%d, %v, want %dx%d", c.name, w, h, err, c.w, c.h)
		}
		if img, err := Decode(data, ""); err != nil || img.Bounds() != image.Rect(0, 0, c.w, c.h) {
			t.Errorf("%s: Decode = %v, %v, want %dx%d", c.name, boundsOf(img), err, c.w, c.h)
		}
	}
}

// av1BitWriter writes big-endian bits for constructing synthetic AV1 Sequence Header OBUs in tests.
type av1BitWriter struct {
	b []byte
	n int
}

func (w *av1BitWriter) write(bitsCount int, val uint64) {
	for i := bitsCount - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		if (val>>i)&1 != 0 {
			w.b[len(w.b)-1] |= 1 << (7 - w.n%8)
		}
		w.n++
	}
}

func (w *av1BitWriter) uvlc(val uint64) {
	if val == 0 {
		w.write(1, 1)
		return
	}
	v := val + 1
	k := bits.Len64(v) - 1
	for range k {
		w.write(1, 0)
	}
	w.write(1, 1)
	w.write(k, v-(1<<k))
}

func (w *av1BitWriter) bytes() []byte {
	w.write(1, 1) // trailing bit
	return w.b
}

func encodeLEB128(v uint64) []byte {
	var out []byte
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			c |= 0x80
		}
		out = append(out, c)
		if v == 0 {
			return out
		}
	}
}

func av1OBU(obuType byte, ext, hasSize bool, payload []byte) []byte {
	hdr := (obuType & 0x0f) << 3
	if ext {
		hdr |= 1 << 2
	}
	if hasSize {
		hdr |= 1 << 1
	}
	out := []byte{hdr}
	if ext {
		out = append(out, 0x28) // temporal_id=1, spatial_id=1
	}
	if hasSize {
		out = append(out, encodeLEB128(uint64(len(payload)))...)
	}
	return append(out, payload...)
}

func reducedSeqHeaderPayload(profile, level uint64, width, height int) []byte {
	var w av1BitWriter
	w.write(3, profile)
	w.write(1, 1) // still_picture
	w.write(1, 1) // reduced_still_picture_header
	w.write(5, level)
	wb := max(bits.Len(uint(width-1)), 1)
	hb := max(bits.Len(uint(height-1)), 1)
	w.write(4, uint64(wb-1))
	w.write(4, uint64(hb-1))
	w.write(wb, uint64(width-1))
	w.write(hb, uint64(height-1))
	return w.bytes()
}

type fullSeqOpts struct {
	profile      uint64
	timing       bool
	equalPic     bool
	uvlcVal      uint64
	uvlcOverflow bool
	decoderModel bool
	initDelay    bool
	opLevels     []uint64
	width        int
	height       int
}

func fullSeqHeaderPayload(o fullSeqOpts) []byte {
	var w av1BitWriter
	w.write(3, o.profile)
	w.write(1, 0) // still_picture
	w.write(1, 0) // reduced_still_picture_header
	if o.timing {
		w.write(1, 1)
		w.write(32, 1)     // num_units_in_display_tick
		w.write(32, 30000) // time_scale
		if o.equalPic {
			w.write(1, 1)
			if o.uvlcOverflow {
				for range 32 {
					w.write(1, 0)
				}
				w.write(1, 1)
			} else {
				w.uvlc(o.uvlcVal)
			}
		} else {
			w.write(1, 0)
		}
		if o.decoderModel {
			w.write(1, 1)
			w.write(5, 9) // buffer_delay_length_minus_1 = 9 -> 10 bits
			w.write(32, 100)
			w.write(5, 7)
			w.write(5, 7)
		} else {
			w.write(1, 0)
		}
	} else {
		w.write(1, 0)
	}
	if o.initDelay {
		w.write(1, 1)
	} else {
		w.write(1, 0)
	}
	w.write(5, uint64(len(o.opLevels)-1))
	for i, lvl := range o.opLevels {
		w.write(12, uint64(i))
		w.write(5, lvl)
		if lvl > 7 {
			w.write(1, 1) // seq_tier
		}
		if o.timing && o.decoderModel {
			if i%2 == 0 {
				w.write(1, 1)
				w.write(10, 50) // decoder_buffer_delay
				w.write(10, 25) // encoder_buffer_delay
				w.write(1, 0)   // low_delay_mode_flag
			} else {
				w.write(1, 0)
			}
		}
		if o.initDelay {
			if i%2 == 0 {
				w.write(1, 1)
				w.write(4, 3)
			} else {
				w.write(1, 0)
			}
		}
	}
	wb := max(bits.Len(uint(o.width-1)), 1)
	hb := max(bits.Len(uint(o.height-1)), 1)
	w.write(4, uint64(wb-1))
	w.write(4, uint64(hb-1))
	w.write(wb, uint64(o.width-1))
	w.write(hb, uint64(o.height-1))
	return w.bytes()
}

// TestParseAV1SequenceHeader verifies reduced and full AV1 Sequence Header OBU parsing,
// OBU framing options, and rejection of malformed or truncated OBUs.
func TestParseAV1SequenceHeader(t *testing.T) {
	reducedCases := [][2]int{{1, 1}, {16, 16}, {512, 512}, {640, 480}, {4096, 2160}, {65536, 65536}}
	for _, dim := range reducedCases {
		payload := reducedSeqHeaderPayload(0, 4, dim[0], dim[1])
		w, h, err := parseAV1SequenceHeader(payload)
		if err != nil || w != dim[0] || h != dim[1] {
			t.Errorf("reduced %dx%d: got %dx%d, %v", dim[0], dim[1], w, h, err)
		}
	}

	fullCases := []struct {
		name string
		opts fullSeqOpts
	}{
		{"minimal full", fullSeqOpts{profile: 0, opLevels: []uint64{4}, width: 320, height: 240}},
		{"timing without equal pic", fullSeqOpts{profile: 1, timing: true, opLevels: []uint64{8}, width: 1920, height: 1080}},
		{"timing with uvlc 0", fullSeqOpts{profile: 0, timing: true, equalPic: true, uvlcVal: 0, opLevels: []uint64{5}, width: 500, height: 360}},
		{"timing with uvlc 137", fullSeqOpts{profile: 2, timing: true, equalPic: true, uvlcVal: 137, opLevels: []uint64{4, 12}, width: 1280, height: 720}},
		{"timing with 32-zero uvlc", fullSeqOpts{profile: 0, timing: true, equalPic: true, uvlcOverflow: true, opLevels: []uint64{9}, width: 800, height: 600}},
		{"decoder model and init delay", fullSeqOpts{
			profile: 1, timing: true, equalPic: true, uvlcVal: 15, decoderModel: true, initDelay: true,
			opLevels: []uint64{4, 12, 15}, width: 2048, height: 1536,
		}},
	}
	for _, c := range fullCases {
		payload := fullSeqHeaderPayload(c.opts)
		w, h, err := parseAV1SequenceHeader(payload)
		if err != nil || w != c.opts.width || h != c.opts.height {
			t.Errorf("%s: got %dx%d, %v, want %dx%d", c.name, w, h, err, c.opts.width, c.opts.height)
		}
		// Every truncated prefix must fail cleanly.
		for cut := range len(payload) - 1 {
			if _, _, err := parseAV1SequenceHeader(payload[:cut]); err == nil {
				t.Errorf("%s: truncated at %d/%d bytes succeeded, want error", c.name, cut, len(payload))
			}
		}
	}

	// Extension header, no-size-field last OBU, and multi-byte padded leb128.
	seq := reducedSeqHeaderPayload(0, 4, 64, 48)
	stream := bytes.Join([][]byte{
		av1OBU(2, false, true, nil),               // TEMPORAL_DELIMITER
		av1OBU(1, true, true, seq),                // SEQUENCE_HEADER with extension
		av1OBU(15, false, false, []byte{0, 0, 0}), // trailing PADDING without size field
	}, nil)
	if err := validateAV1Stream(heif.AVIFStream{Width: 64, Height: 48, Samples: [][]byte{stream}}); err != nil {
		t.Errorf("valid OBU stream with extension and unsized tail failed: %v", err)
	}

	// Padded 8-byte LEB128 encoding of len(seq).
	paddedLen := []byte{byte(len(seq)) | 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}
	paddedOBU := bytes.Join([][]byte{{(obuSequenceHeader << 3) | 2}, paddedLen, seq}, nil)
	if err := validateAV1Stream(heif.AVIFStream{Width: 64, Height: 48, Samples: [][]byte{paddedOBU}}); err != nil {
		t.Errorf("valid 8-byte padded LEB128 failed: %v", err)
	}

	// Two sequence headers where the second lies must be refused.
	twoSeqs := append(av1OBU(1, false, true, seq), av1OBU(1, false, true, reducedSeqHeaderPayload(0, 4, 512, 512))...)
	if err := validateAV1Stream(heif.AVIFStream{Width: 64, Height: 48, Samples: [][]byte{twoSeqs}}); err == nil {
		t.Error("stream with second oversized Sequence Header OBU was accepted")
	}

	// Sequence header carried in av1C configOBUs when sample has only a frame OBU.
	av1CWithSeq := append([]byte{0x81, 0x01, 0x0c, 0x00}, av1OBU(1, false, true, seq)...)
	frameOnly := av1OBU(6, false, true, []byte{0x10, 0x00})
	if err := validateAV1Stream(heif.AVIFStream{Width: 64, Height: 48, Config: av1CWithSeq, Samples: [][]byte{frameOnly}}); err != nil {
		t.Errorf("valid sequence header in av1C configOBUs failed: %v", err)
	}
	badAv1C := append([]byte{0x81, 0x01, 0x0c, 0x00}, av1OBU(1, false, true, reducedSeqHeaderPayload(0, 4, 512, 512))...)
	if err := validateAV1Stream(heif.AVIFStream{Width: 64, Height: 48, Config: badAv1C, Samples: [][]byte{frameOnly}}); err == nil {
		t.Error("mismatched sequence header in av1C configOBUs was accepted")
	}

	// Malformed/truncated OBU cases.
	var badReducedStill av1BitWriter
	badReducedStill.write(3, 0) // profile 0
	badReducedStill.write(1, 0) // still_picture = 0
	badReducedStill.write(1, 1) // reduced_still_picture_header = 1 (illegal)
	badReducedStill.write(5, 4)
	badReducedStill.write(4, 3)
	badReducedStill.write(4, 3)
	badReducedStill.write(4, 15)
	badReducedStill.write(4, 15)

	badOBUs := map[string]heif.AVIFStream{
		"forbidden bit set":       {Width: 64, Height: 48, Samples: [][]byte{{0x88, 0x00}}},
		"truncated extension":     {Width: 64, Height: 48, Samples: [][]byte{{(1 << 3) | (1 << 2) | (1 << 1)}}},
		"truncated leb128":        {Width: 64, Height: 48, Samples: [][]byte{{(1 << 3) | 2, 0x80}}},
		"9-byte leb128":           {Width: 64, Height: 48, Samples: [][]byte{{(1 << 3) | 2, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}}},
		"overflowing leb128":      {Width: 64, Height: 48, Samples: [][]byte{{(1 << 3) | 2, 0x80, 0x80, 0x80, 0x80, 0x10}}},
		"size past EOF":           {Width: 64, Height: 48, Samples: [][]byte{{(1 << 3) | 2, 50, 0x00}}},
		"invalid seq_profile 3":   {Width: 64, Height: 48, Samples: [][]byte{av1OBU(1, false, true, reducedSeqHeaderPayload(3, 4, 64, 48))}},
		"reduced without still":   {Width: 16, Height: 16, Samples: [][]byte{av1OBU(1, false, true, badReducedStill.bytes())}},
		"missing sequence header": {Width: 64, Height: 48, Samples: [][]byte{frameOnly}},
		"empty sample":            {Width: 64, Height: 48, Samples: [][]byte{nil}},
		"truncated av1C":          {Width: 64, Height: 48, Config: []byte{0x81, 0x00}, Samples: [][]byte{av1OBU(1, false, true, seq)}},
		"bad av1C marker":         {Width: 64, Height: 48, Config: []byte{0x01, 0x00, 0x00, 0x00}, Samples: [][]byte{av1OBU(1, false, true, seq)}},
	}
	for name, s := range badOBUs {
		if err := validateAV1Stream(s); err == nil {
			t.Errorf("%s: validateAV1Stream returned nil, want error", name)
		}
	}
}

// avifItemSpec defines one item in a synthetic AVIF container for validation tests.
type avifItemSpec struct {
	id       uint16
	typ      string
	w, h     uint32
	data     []byte
	auxURN   string
	dimgRefs []uint16
	auxlTo   uint16
}

// buildAVIFContainer builds a minimal ISOBMFF AVIF container with item data stored in idat.
func buildAVIFContainer(primary uint16, items []avifItemSpec) []byte {
	ftyp := isoBox("ftyp", []byte("avif"), be32(0), []byte("mif1avif"))
	hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
	pitm := isoFull("pitm", 0, be16(primary))

	var infes [][]byte
	var idat bytes.Buffer
	var ilocEntries [][]byte
	var ipcoBoxes [][]byte
	var ipmaEntries [][]byte
	var irefBoxes [][]byte

	propIdx := byte(0)
	addProp := func(b []byte) byte {
		ipcoBoxes = append(ipcoBoxes, b)
		propIdx++
		return propIdx
	}

	av1CIdx := addProp(isoBox("av1C", []byte{0x81, 0x01, 0x0c, 0x00}))

	for _, it := range items {
		infes = append(infes, isoFull("infe", 2, be16(it.id), be16(0), []byte(it.typ), []byte{0}))

		if len(it.data) > 0 {
			off := uint32(idat.Len())
			idat.Write(it.data)
			// iloc version 1: itemID(2), construction_method=1(2), dref=0(2), extent_count=1(2), off(4), len(4)
			ilocEntries = append(ilocEntries, bytes.Join([][]byte{
				be16(it.id), be16(1), be16(0), be16(1), be32(off), be32(uint32(len(it.data))),
			}, nil))
		}

		ispeIdx := addProp(isoFull("ispe", 0, be32(it.w), be32(it.h)))
		assocs := []byte{ispeIdx}
		if it.typ == "av01" {
			assocs = append(assocs, 0x80|av1CIdx)
		}
		if it.auxURN != "" {
			auxIdx := addProp(isoFull("auxC", 0, append([]byte(it.auxURN), 0)))
			assocs = append(assocs, 0x80|auxIdx)
		}
		ipmaEntries = append(ipmaEntries, bytes.Join([][]byte{
			be16(it.id), {byte(len(assocs))}, assocs,
		}, nil))

		if len(it.dimgRefs) > 0 {
			refs := [][]byte{be16(it.id), be16(uint16(len(it.dimgRefs)))}
			for _, to := range it.dimgRefs {
				refs = append(refs, be16(to))
			}
			irefBoxes = append(irefBoxes, isoBox("dimg", refs...))
		}
		if it.auxlTo != 0 {
			irefBoxes = append(irefBoxes, isoBox("auxl", be16(it.id), be16(1), be16(it.auxlTo)))
		}
	}

	iinf := isoFull("iinf", 0, be16(uint16(len(items))), bytes.Join(infes, nil))
	iloc := isoFull("iloc", 1, []byte{0x44, 0x00}, be16(uint16(len(ilocEntries))), bytes.Join(ilocEntries, nil))
	iprp := isoBox("iprp", isoBox("ipco", ipcoBoxes...), isoFull("ipma", 0, be32(uint32(len(ipmaEntries))), bytes.Join(ipmaEntries, nil)))

	metaChildren := [][]byte{hdlr, pitm, iinf, iloc, iprp}
	if len(irefBoxes) > 0 {
		metaChildren = append(metaChildren, isoFull("iref", 0, irefBoxes...))
	}
	if idat.Len() > 0 {
		metaChildren = append(metaChildren, isoBox("idat", idat.Bytes()))
	}
	return append(ftyp, isoFull("meta", 0, metaChildren...)...)
}

func gridPayload(rows, cols byte, w, h uint16) []byte {
	return bytes.Join([][]byte{{0, 0, rows - 1, cols - 1}, be16(w), be16(h)}, nil)
}

func av1ItemData(w, h int) []byte {
	return append(av1OBU(2, false, true, nil), av1OBU(1, false, true, reducedSeqHeaderPayload(0, 4, w, h))...)
}

// TestAVIFOversizedAndMismatchedCodedFramesRefused verifies that mismatched or bomb-sized AV1 Sequence Header OBUs
// are rejected before avif.Decode runs.
func TestAVIFOversizedAndMismatchedCodedFramesRefused(t *testing.T) {
	// Smaller AV1 frame (512x512) under larger ispe (1024x1024) must also be rejected.
	larger := bytes.Clone(avifTestImage(t, "test8.avif"))
	at := bytes.Index(larger, []byte("ispe"))
	copy(larger[at+8:], append(be32(1024), be32(1024)...))
	if _, err := Decode(larger, "image/avif"); err == nil {
		t.Error("Decode accepted 512x512 AV1 frame under 1024x1024 ispe")
	}

	// Bomb-sized AV1 frame (20000x20000) hidden under a 16x16 ispe must return *Bomb before decoding.
	bombAVIF := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "av01", w: 16, h: 16, data: av1ItemData(20000, 20000)},
	})
	var bomb *Bomb
	if _, err := Decode(bombAVIF, "image/avif"); !errors.As(err, &bomb) {
		t.Errorf("decoding 20000x20000 AV1 under 16x16 ispe returned %v, want *Bomb", err)
	}
}

// TestAVIFGridValidation verifies container and AV1 Sequence Header validation for grid AVIF images.
func TestAVIFGridValidation(t *testing.T) {
	tileOK := av1ItemData(64, 64)
	validGrid := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "grid", w: 100, h: 80, data: gridPayload(2, 2, 100, 80), dimgRefs: []uint16{2, 3, 4, 5}},
		{id: 2, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 3, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 4, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 5, typ: "av01", w: 64, h: 64, data: tileOK},
	})
	if err := validateAVIF(validGrid, 100, 80); err != nil {
		t.Errorf("valid 2x2 grid rejected: %v", err)
	}

	// Repeated tile item IDs should be deduplicated and accepted.
	repeatedTile := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "grid", w: 100, h: 80, data: gridPayload(2, 2, 100, 80), dimgRefs: []uint16{2, 2, 2, 2}},
		{id: 2, typ: "av01", w: 64, h: 64, data: tileOK},
	})
	if err := validateAVIF(repeatedTile, 100, 80); err != nil {
		t.Errorf("valid grid with repeated tile ID rejected: %v", err)
	}

	// One tile lying about its AV1 coded dimensions (512x512 vs 64x64 ispe) must be refused.
	lyingTile := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "grid", w: 100, h: 80, data: gridPayload(2, 2, 100, 80), dimgRefs: []uint16{2, 3, 4, 5}},
		{id: 2, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 3, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 4, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 5, typ: "av01", w: 64, h: 64, data: av1ItemData(512, 512)},
	})
	if err := validateAVIF(lyingTile, 100, 80); err == nil {
		t.Error("grid with mismatched tile AV1 dimensions was accepted")
	}

	// A grid with an ImageGrid canvas differing from its ispe must fail.
	badCanvas := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "grid", w: 100, h: 80, data: gridPayload(2, 2, 128, 80), dimgRefs: []uint16{2, 3, 4, 5}},
		{id: 2, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 3, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 4, typ: "av01", w: 64, h: 64, data: tileOK},
		{id: 5, typ: "av01", w: 64, h: 64, data: tileOK},
	})
	if err := validateAVIF(badCanvas, 100, 80); err == nil {
		t.Error("grid with canvas larger than ispe was accepted")
	}

	// Oversized overhanging tile on a tiny canvas must be refused.
	hugeTile := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "grid", w: 16, h: 16, data: gridPayload(1, 1, 16, 16), dimgRefs: []uint16{2}},
		{id: 2, typ: "av01", w: 4096, h: 16, data: av1ItemData(4096, 16)},
	})
	if err := validateAVIF(hugeTile, 16, 16); err == nil {
		t.Error("grid with oversized overhanging tile was accepted")
	}
}

// TestAVIFAlphaValidation verifies validation of auxiliary alpha items (both still and grid alpha).
func TestAVIFAlphaValidation(t *testing.T) {
	const alphaURN = "urn:mpeg:mpegB:cicp:systems:auxiliary:alpha"

	validAlpha := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "av01", w: 64, h: 64, data: av1ItemData(64, 64)},
		{id: 2, typ: "av01", w: 64, h: 64, data: av1ItemData(64, 64), auxURN: alphaURN, auxlTo: 1},
	})
	if err := validateAVIF(validAlpha, 64, 64); err != nil {
		t.Errorf("valid AVIF with alpha rejected: %v", err)
	}

	// Alpha ispe larger than primary must be refused.
	bigAlphaIspe := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "av01", w: 64, h: 64, data: av1ItemData(64, 64)},
		{id: 2, typ: "av01", w: 128, h: 64, data: av1ItemData(128, 64), auxURN: alphaURN, auxlTo: 1},
	})
	if err := validateAVIF(bigAlphaIspe, 64, 64); err == nil {
		t.Error("AVIF with alpha ispe larger than primary was accepted")
	}

	// Alpha item with matching ispe but oversized AV1 Sequence Header must be refused.
	lyingAlpha := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "av01", w: 64, h: 64, data: av1ItemData(64, 64)},
		{id: 2, typ: "av01", w: 64, h: 64, data: av1ItemData(512, 512), auxURN: alphaURN, auxlTo: 1},
	})
	if err := validateAVIF(lyingAlpha, 64, 64); err == nil {
		t.Error("AVIF with mismatched alpha AV1 dimensions was accepted")
	}

	// Grid alpha referencing a lying alpha tile must be refused.
	lyingGridAlpha := buildAVIFContainer(1, []avifItemSpec{
		{id: 1, typ: "grid", w: 100, h: 80, data: gridPayload(2, 2, 100, 80), dimgRefs: []uint16{2, 2, 2, 2}},
		{id: 2, typ: "av01", w: 64, h: 64, data: av1ItemData(64, 64)},
		{id: 3, typ: "grid", w: 100, h: 80, data: gridPayload(2, 2, 100, 80), dimgRefs: []uint16{4, 4, 4, 5}, auxURN: alphaURN, auxlTo: 1},
		{id: 4, typ: "av01", w: 64, h: 64, data: av1ItemData(64, 64)},
		{id: 5, typ: "av01", w: 64, h: 64, data: av1ItemData(512, 512)},
	})
	if err := validateAVIF(lyingGridAlpha, 100, 80); err == nil {
		t.Error("AVIF with lying tile inside alpha grid was accepted")
	}
}

// buildAVIFSequence builds a moov-only AVIF image sequence with one av01 pict track and the given samples.
func buildAVIFSequence(w, h uint16, samples ...[]byte) []byte {
	ftyp := isoBox("ftyp", []byte("avis"), be32(0), []byte("msf1avis"))
	var media bytes.Buffer
	var sizes []byte
	for _, s := range samples {
		media.Write(s)
		sizes = append(sizes, be32(uint32(len(s)))...)
	}
	entry := make([]byte, 78)
	binary.BigEndian.PutUint16(entry[6:], 1)
	binary.BigEndian.PutUint16(entry[24:], w)
	binary.BigEndian.PutUint16(entry[26:], h)
	stsd := isoFull("stsd", 0, be32(1), isoBox("av01", entry, isoBox("av1C", []byte{0x81, 0x01, 0x0c, 0x00})))
	stsz := isoFull("stsz", 0, be32(0), be32(uint32(len(samples))), sizes)
	stsc := isoFull("stsc", 0, be32(1), be32(1), be32(uint32(len(samples))), be32(1))
	stts := isoFull("stts", 0, be32(1), be32(uint32(len(samples))), be32(1000))
	moov := func(at uint32) []byte {
		mdhd := isoFull("mdhd", 0, be32(0), be32(0), be32(1000), be32(1000), be16(0), be16(0))
		hdlr := isoFull("hdlr", 0, be32(0), []byte("pict"), make([]byte, 12), []byte{0})
		stbl := isoBox("stbl", stsd, stsz, isoFull("stco", 0, be32(1), be32(at)), stsc, stts)
		return isoBox("moov", isoBox("trak", isoBox("mdia", mdhd, hdlr, isoBox("minf", stbl))))
	}
	at := uint32(len(ftyp) + len(moov(0)) + 8)
	return bytes.Join([][]byte{ftyp, moov(at), isoBox("mdat", media.Bytes())}, nil)
}

// buildAVIFSequenceWithAlpha builds a moov-only AVIF sequence with a pict color track and an auxv alpha track.
func buildAVIFSequenceWithAlpha(w, h, alphaW, alphaH uint16, colorSample, alphaSample []byte) []byte {
	ftyp := isoBox("ftyp", []byte("avis"), be32(0), []byte("msf1avis"))
	const alphaURN = "urn:mpeg:mpegB:cicp:systems:auxiliary:alpha"

	makeTrack := func(id uint32, handler string, tw, th uint16, sampleLen int, at uint32, auxTo uint32, auxURN string) []byte {
		tkhd := isoFull("tkhd", 0, be32(0), be32(0), be32(id), be32(0), be32(1000))
		mdhd := isoFull("mdhd", 0, be32(0), be32(0), be32(1000), be32(1000), be16(0), be16(0))
		hdlr := isoFull("hdlr", 0, be32(0), []byte(handler), make([]byte, 12), []byte{0})
		entry := make([]byte, 78)
		binary.BigEndian.PutUint16(entry[6:], 1)
		binary.BigEndian.PutUint16(entry[24:], tw)
		binary.BigEndian.PutUint16(entry[26:], th)
		children := [][]byte{entry, isoBox("av1C", []byte{0x81, 0x01, 0x0c, 0x00})}
		if auxURN != "" {
			children = append(children, isoFull("auxi", 0, append([]byte(auxURN), 0)))
		}
		stsd := isoFull("stsd", 0, be32(1), isoBox("av01", children...))
		stsz := isoFull("stsz", 0, be32(0), be32(1), be32(uint32(sampleLen)))
		stco := isoFull("stco", 0, be32(1), be32(at))
		stsc := isoFull("stsc", 0, be32(1), be32(1), be32(1), be32(1))
		stts := isoFull("stts", 0, be32(1), be32(1), be32(1000))
		stbl := isoBox("stbl", stsd, stsz, stco, stsc, stts)
		parts := [][]byte{tkhd}
		if auxTo != 0 {
			parts = append(parts, isoBox("tref", isoBox("auxl", be32(auxTo))))
		}
		parts = append(parts, isoBox("mdia", mdhd, hdlr, isoBox("minf", stbl)))
		return isoBox("trak", parts...)
	}

	moov := func(colorAt, alphaAt uint32) []byte {
		return isoBox("moov",
			makeTrack(1, "pict", w, h, len(colorSample), colorAt, 0, ""),
			makeTrack(2, "auxv", alphaW, alphaH, len(alphaSample), alphaAt, 1, alphaURN),
		)
	}
	base := uint32(len(ftyp) + len(moov(0, 0)) + 8)
	media := append(bytes.Clone(colorSample), alphaSample...)
	return bytes.Join([][]byte{ftyp, moov(base, base+uint32(len(colorSample))), isoBox("mdat", media)}, nil)
}

// TestAVIFSequenceValidation verifies AV1 Sequence Header validation for av01 sequence tracks.
func TestAVIFSequenceValidation(t *testing.T) {
	// Real animated test.avifs with its stsd dimensions mutated must fail Decode.
	mutated := bytes.Clone(avifTestImage(t, "test.avifs"))
	stsdAt := bytes.Index(mutated, []byte("stsd"))
	av01At := bytes.Index(mutated[stsdAt:], []byte("av01"))
	if stsdAt < 0 || av01At < 0 {
		t.Fatal("test.avifs missing stsd/av01")
	}
	binary.BigEndian.PutUint16(mutated[stsdAt+av01At+4+24:], 32)
	binary.BigEndian.PutUint16(mutated[stsdAt+av01At+4+26:], 32)
	if _, err := Decode(mutated, "image/avif"); err == nil {
		t.Error("Decode accepted test.avifs with mismatched stsd dimensions")
	}

	// Valid moov-only sequence: sample 0 has a matching seq header, sample 1 has only a frame OBU.
	seqOK := buildAVIFSequence(64, 48, av1ItemData(64, 48), av1OBU(6, false, true, []byte{0x10, 0x00}))
	if err := validateAVIF(seqOK, 64, 48); err != nil {
		t.Errorf("valid moov-only AVIF sequence rejected: %v", err)
	}

	// Sample 0 with mismatched AV1 dimensions must be refused.
	badFirst := buildAVIFSequence(64, 48, av1ItemData(512, 512))
	if err := validateAVIF(badFirst, 64, 48); err == nil {
		t.Error("AVIF sequence with mismatched first sample was accepted")
	}

	// Later sample injecting a larger AV1 Sequence Header must be refused.
	badLater := buildAVIFSequence(64, 48, av1ItemData(64, 48), av1ItemData(512, 512))
	if err := validateAVIF(badLater, 64, 48); err == nil {
		t.Error("AVIF sequence with oversized Sequence Header in sample 1 was accepted")
	}

	// Alpha track validation: matching passes, oversized stsd or lying alpha sample fails.
	seqAlphaOK := buildAVIFSequenceWithAlpha(64, 48, 64, 48, av1ItemData(64, 48), av1ItemData(64, 48))
	if err := validateAVIF(seqAlphaOK, 64, 48); err != nil {
		t.Errorf("valid AVIF sequence with alpha track rejected: %v", err)
	}
	seqAlphaBig := buildAVIFSequenceWithAlpha(64, 48, 128, 48, av1ItemData(64, 48), av1ItemData(128, 48))
	if err := validateAVIF(seqAlphaBig, 64, 48); err == nil {
		t.Error("AVIF sequence with alpha track larger than color track was accepted")
	}
	seqAlphaLie := buildAVIFSequenceWithAlpha(64, 48, 64, 48, av1ItemData(64, 48), av1ItemData(512, 512))
	if err := validateAVIF(seqAlphaLie, 64, 48); err == nil {
		t.Error("AVIF sequence with mismatched alpha sample AV1 dimensions was accepted")
	}
}

// boundsOf returns img.Bounds(), or an empty rectangle when img is nil.
func boundsOf(img image.Image) image.Rectangle {
	if img == nil {
		return image.Rectangle{}
	}
	return img.Bounds()
}
