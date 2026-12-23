package heif

import (
	"errors"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/icebath/v2/internal/heic/hevc"
)

// maxItems bounds the items a meta box may describe, and the references between them. A real image has a few hundred at most:
// the tiles of a grid, their alpha planes and a thumbnail.
const maxItems = 1 << 16

// maxProps bounds the properties of a meta box. An ipma association addresses at most 0x7fff of them, so more can never apply to
// an item.
const maxProps = 1 << 15

// maxAssociations bounds the property associations of a meta box, across its items: four for each of maxItems, where an image
// item carries its hvcC, ispe, pixi and colr. Each costs one or two bytes of ipma and four in memory, so the bound holds them to a
// megabyte whatever the box declares.
const maxAssociations = 4 * maxItems

// ErrInvalid is returned when a file is not a HEIF, or is malformed past the
// point where anything can be decoded from it.
var ErrInvalid = errors.New("heic: invalid file")

type reader struct {
	b   []byte
	i   int
	err bool
}

func (r *reader) remaining() int {
	if r.err {
		return 0
	}

	return len(r.b) - r.i
}

func (r *reader) fail() {
	r.err = true
	r.i = len(r.b)
}

func (r *reader) bytes(n int) []byte {
	if n < 0 || r.remaining() < n {
		r.fail()

		return nil
	}
	v := r.b[r.i : r.i+n]
	r.i += n

	return v
}

func (r *reader) skip(n int) {
	r.bytes(n)
}

func (r *reader) u8() uint8 {
	b := r.bytes(1)
	if b == nil {
		return 0
	}

	return b[0]
}

func (r *reader) uint(n int) uint64 {
	b := r.bytes(n)
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}

	return v
}

func (r *reader) u16() uint16 { return uint16(r.uint(2)) }
func (r *reader) u32() uint32 { return uint32(r.uint(4)) }
func (r *reader) u64() uint64 { return r.uint(8) }

// boxNames interns the four-character codes the parser compares against, so
// reading a header allocates nothing. An unknown box is skipped on its size
// alone, and its name never leaves this function.
var boxNames = sync.OnceValue(func() map[[4]byte]string {
	m := make(map[[4]byte]string)

	for _, s := range []string{
		"ftyp", "meta", "hdlr", "pitm", "iinf", "infe", "iloc", "iref", "iprp",
		"ipco", "ipma", "hvcC", "av1C", "ispe", "colr", "pixi", "irot", "imir", "clap",
		"auxC", "idat", "mdat", "moov", "trak", "mdia", "minf", "stbl", "stsd",
		"stts", "stsc", "stsz", "stco", "co64", "tkhd", "mvhd", "hvc1", "hvc2", "av01",
		"grid", "iden", "iovl", "dimg", "auxl", "auxv", "vide", "Exif", "mime", "iprd",
		"free", "skip", "url ", "dinf", "dref",
	} {
		m[[4]byte([]byte(s))] = s
	}

	return m
})

func (r *reader) str4() string {
	b := r.bytes(4)
	if b == nil {
		return ""
	}

	if s, ok := boxNames()[[4]byte(b)]; ok {
		return s
	}

	return string(b)
}

func (r *reader) cstr() string {
	for j := r.i; j < len(r.b); j++ {
		if r.b[j] == 0 {
			s := string(r.b[r.i:j])
			r.i = j + 1

			return s
		}
	}
	r.fail()

	return ""
}

func (r *reader) fullBox() (uint8, uint32) {
	v := r.u32()

	return uint8(v >> 24), v & 0xffffff
}

// eachBox calls fn for every box in b.
func eachBox(b []byte, fn func(typ string, payload []byte) error) error {
	r := &reader{b: b}

	for r.remaining() >= 8 {
		start := r.i
		size := uint64(r.u32())
		typ := r.str4()
		hdr := 8

		switch size {
		case 1:
			size = r.u64()
			hdr = 16
		case 0:
			size = uint64(len(b) - start)
		}
		if r.err || size < uint64(hdr) || size > uint64(len(b)-start) {
			return ErrInvalid
		}

		payload := b[start+hdr : start+int(size)]
		if typ == "uuid" {
			r.i = start + int(size)

			continue
		}
		if err := fn(typ, payload); err != nil {
			return err
		}
		r.i = start + int(size)
	}

	if r.err {
		return ErrInvalid
	}

	return nil
}

type extent struct {
	off, len uint64
}

type item struct {
	id          uint32
	typ         string
	contentType string
	extents     []extent

	method     uint8
	baseOffset uint64

	props []itemProp

	unsupported bool

	// located and associated record that an iloc entry and an ipma entry were read for the item, which a file gives once each
	located    bool
	associated bool
}

// itemProp is one ipma association: the index of the property in ipco, which ipma addresses in 15 bits, and whether the item
// cannot be processed without it. Four bytes each keep every association a meta box may hold within a megabyte.
type itemProp struct {
	idx       uint16
	essential bool
}

type itemRef struct {
	typ  string
	from uint32
	to   []uint32
}

type property struct {
	typ string

	w, h  uint32
	hvcC  *hevc.Config
	av1C  []byte
	pixi  []uint8
	auxC  string
	angle uint8
	axis  uint8
	clap  [8]uint32
	colr  *colorInfo
}

type colorInfo struct {
	icc       []byte
	primaries uint16
	transfer  uint16
	matrix    uint16
	fullRange bool
	hasNCLX   bool
}

type metaBox struct {
	primary uint32
	items   map[uint32]*item
	order   []uint32
	props   []property
	refs    []itemRef
	idat    []byte

	// associations counts the property associations ipma made, against maxAssociations
	associations int

	// alphas maps an item to the auxiliary item that carries its alpha, resolved once from the auxl references in their order
	alphas map[uint32]*item
}

// source is the file, addressed by range. b carries it when it is buffered,
// and r reads it a range at a time when it is not.
type source struct {
	b    []byte
	r    io.ReaderAt
	size uint64

	// left is how many more bytes a decode may read out of the file, shared with the views of its idat
	left *atomic.Int64
}

func memSource(b []byte) *source {
	return &source{b: b, size: uint64(len(b)), left: allowance(uint64(len(b)))}
}

// allowance returns how many bytes a decode may read from a file that holds size bytes: twice the file, which covers its boxes and
// every item and sample read once, and a megabyte for the box headers of a small file. Extents or samples that overlap, or tiles
// that repeat one item, cannot make a decode read and copy the same bytes beyond it.
func allowance(size uint64) *atomic.Int64 {
	left := new(atomic.Int64)
	left.Store(int64(min(size, math.MaxInt64/4)*2 + 1<<20))

	return left
}

// at returns n bytes at off. It aliases a buffered file, so the result must
// not be written to.
func (s *source) at(off, n uint64) ([]byte, error) {
	if off > s.size || n > s.size-off {
		return nil, ErrInvalid
	}

	if s.left.Add(-int64(n)) < 0 {
		return nil, ErrInvalid
	}

	if s.r == nil {
		return s.b[off : off+n], nil
	}

	buf := make([]byte, n)

	_, err := io.ReadFull(io.NewSectionReader(s.r, int64(off), int64(n)), buf)

	switch {
	case err == nil:
		return buf, nil
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return nil, ErrInvalid
	}

	return nil, err
}

// eachBox reports where each top level payload lives without reading it.
func (s *source) eachBox(fn func(typ string, off, n uint64) error) error {
	for off := uint64(0); off+8 <= s.size; {
		b, err := s.at(off, 8)
		if err != nil {
			return err
		}

		r := &reader{b: b}
		size := uint64(r.u32())
		typ := r.str4()
		head := uint64(8)

		switch size {
		case 1:
			if off+16 > s.size {
				return ErrInvalid
			}

			b, err = s.at(off+8, 8)
			if err != nil {
				return err
			}

			rr := &reader{b: b}
			size = rr.u64()
			head = 16
			r.err = r.err || rr.err

		case 0:
			size = s.size - off
		}

		if r.err || size < head || size > s.size-off {
			return ErrInvalid
		}

		if typ != "uuid" {
			if err := fn(typ, off+head, size-head); err != nil {
				return err
			}
		}

		off += size
	}

	return nil
}

// maxHeaderBox bounds a box eachBoxReader buffers, since its size comes from
// the file being read.
const maxHeaderBox = 64 << 20

// errStop ends a walk from inside the callback.
var errStop = errors.New("heic: stop")

// eachBoxReader walks the top-level boxes of a stream. fn reads as much of a
// box as it wants from body, whose length is n, or -1 when the box runs to the
// end of the file; the rest is discarded before the next box. Boxes fn does
// not read are never buffered, so a caller after the header alone does not pay
// for the media data behind it.
func eachBoxReader(r io.Reader, fn func(typ string, n int64, body io.Reader) error) error {
	var hdr [16]byte

	for {
		// A short read at a box boundary is the end of the walk, which is
		// what the in-memory form does with a trailing partial header.
		if _, err := io.ReadFull(r, hdr[:8]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}

			return ErrInvalid
		}

		size := uint64(hdr[0])<<24 | uint64(hdr[1])<<16 | uint64(hdr[2])<<8 | uint64(hdr[3])
		typ := string(hdr[4:8])
		head := uint64(8)

		if size == 1 {
			if _, err := io.ReadFull(r, hdr[8:16]); err != nil {
				return ErrInvalid
			}

			size = 0
			for _, b := range hdr[8:16] {
				size = size<<8 | uint64(b)
			}

			head = 16
		}

		n := int64(-1)
		if size != 0 {
			// A size past the largest int64 would turn negative, which
			// stands for a box that runs to the end of the file.
			if size < head || size-head > math.MaxInt64 {
				return ErrInvalid
			}

			n = int64(size - head)
		}

		body := &io.LimitedReader{R: r, N: maxHeaderBox}
		if n >= 0 {
			body.N = n
		}

		err := fn(typ, n, body)

		if _, derr := io.Copy(io.Discard, body); derr != nil {
			return ErrInvalid
		}

		if err != nil {
			return err
		}

		if n < 0 {
			return nil
		}
	}
}

// boxBytes reads a whole box payload, refusing one too large to be a header. The buffer grows with the bytes actually read, so a
// header that declares more than the stream holds costs what the stream holds, not what it declares.
func boxBytes(body io.Reader, n int64) ([]byte, error) {
	if n < 0 {
		return io.ReadAll(body)
	}

	if n > maxHeaderBox {
		return nil, ErrInvalid
	}

	b, err := io.ReadAll(io.LimitReader(body, n))
	if err != nil || int64(len(b)) != n {
		return nil, ErrInvalid
	}

	return b, nil
}

func parseMeta(payload []byte) (*metaBox, error) {
	r := &reader{b: payload}
	r.fullBox()
	if r.err {
		return nil, ErrInvalid
	}

	m := &metaBox{items: map[uint32]*item{}}

	err := eachBox(payload[r.i:], func(typ string, b []byte) error {
		switch typ {
		case "pitm":
			rr := &reader{b: b}
			v, _ := rr.fullBox()
			if v == 0 {
				m.primary = uint32(rr.u16())
			} else {
				m.primary = rr.u32()
			}
			if rr.err {
				return ErrInvalid
			}

		case "iloc":
			return m.parseIloc(b)

		case "iinf":
			return m.parseIinf(b)

		case "iref":
			return m.parseIref(b)

		case "idat":
			m.idat = b

		case "iprp":
			return eachBox(b, func(typ string, b []byte) error {
				switch typ {
				case "ipco":
					return m.parseIpco(b)
				case "ipma":
					return m.parseIpma(b)
				}

				return nil
			})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	m.markUnsupported()
	m.resolveAlphas()

	return m, nil
}

// resolveAlphas maps each item to its alpha: the first auxl reference that names it first among its images, and comes from a
// supported item whose auxC is an alpha URN. One pass over the references serves every lookup, so a grid whose tiles each ask
// for their alpha costs as many lookups as it has tiles, not tiles times references.
func (m *metaBox) resolveAlphas() {
	m.alphas = map[uint32]*item{}

	for _, r := range m.refs {
		if r.typ != "auxl" || len(r.to) == 0 {
			continue
		}

		if _, done := m.alphas[r.to[0]]; done {
			continue
		}

		it := m.items[r.from]
		if it == nil || it.unsupported {
			continue
		}

		if p := m.prop(it, "auxC"); p != nil && isAlphaURN(p.auxC) {
			m.alphas[r.to[0]] = it
		}
	}
}

// knownProps are the property types this reader implements. An item with an
// essential association to anything else must not be processed.
var knownProps = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"ispe": true, "hvcC": true, "pixi": true, "auxC": true,
		"irot": true, "imir": true, "clap": true, "colr": true,
	}
})

func (m *metaBox) markUnsupported() {
	known := knownProps()
	for _, it := range m.items {
		for _, ip := range it.props {
			if !ip.essential {
				continue
			}
			if p := m.propAt(ip); p == nil || !known[p.typ] {
				it.unsupported = true

				break
			}
		}
	}
}

// item returns the item with this ID, adding it when the meta box holds fewer than maxItems, and nil when it is full.
func (m *metaBox) item(id uint32) *item {
	it := m.items[id]
	if it == nil {
		if len(m.items) >= maxItems {
			return nil
		}

		it = &item{id: id}
		m.items[id] = it
		m.order = append(m.order, id)
	}

	return it
}

func (m *metaBox) parseIloc(b []byte) error {
	r := &reader{b: b}
	v, _ := r.fullBox()

	sizes := r.u8()
	offSize, lenSize := int(sizes>>4), int(sizes&0xf)
	sizes = r.u8()
	baseSize, idxSize := int(sizes>>4), int(sizes&0xf)
	if v < 1 {
		idxSize = 0
	}
	for _, n := range []int{offSize, lenSize, baseSize, idxSize} {
		if n != 0 && n != 4 && n != 8 {
			return ErrInvalid
		}
	}

	count := int(r.u16())
	if v == 2 {
		r.i -= 2
		count = int(r.u32())
	}

	for range count {
		var id uint32
		if v < 2 {
			id = uint32(r.u16())
		} else {
			id = r.u32()
		}
		it := m.item(id)
		if r.err || it == nil || it.located {
			return ErrInvalid
		}
		it.located = true
		if v >= 1 {
			it.method = uint8(r.u16() & 0xf)
		}
		r.skip(2)
		it.baseOffset = r.uint(baseSize)

		// An extent whose fields all have size zero takes no bytes and names the rest of the file, so one is all an item can
		// use; any other count must fit the bytes left.
		n := int(r.u16())
		if width := idxSize + offSize + lenSize; (width == 0 && n > 1) || (width > 0 && n > r.remaining()/width) {
			return ErrInvalid
		}
		for range n {
			r.skip(idxSize)
			off := r.uint(offSize)
			l := r.uint(lenSize)
			if r.err {
				return ErrInvalid
			}
			it.extents = append(it.extents, extent{off: off, len: l})
		}
		if r.err {
			return ErrInvalid
		}
	}

	return nil
}

func (m *metaBox) parseIinf(b []byte) error {
	r := &reader{b: b}
	v, _ := r.fullBox()
	if v == 0 {
		r.u16()
	} else {
		r.u32()
	}
	if r.err {
		return ErrInvalid
	}

	return eachBox(b[r.i:], func(typ string, b []byte) error {
		if typ != "infe" {
			return nil
		}
		rr := &reader{b: b}
		v, _ := rr.fullBox()
		if v < 2 {
			return nil
		}

		var id uint32
		if v == 2 {
			id = uint32(rr.u16())
		} else {
			id = rr.u32()
		}
		rr.skip(2)
		itemType := rr.str4()
		if rr.err {
			return ErrInvalid
		}

		it := m.item(id)
		if it == nil {
			return ErrInvalid
		}
		it.typ = itemType

		if itemType == "mime" {
			rr.cstr()
			if ct := rr.cstr(); !rr.err {
				it.contentType = ct
			}
		}

		return nil
	})
}

func (m *metaBox) parseIref(b []byte) error {
	r := &reader{b: b}
	v, _ := r.fullBox()
	if r.err {
		return ErrInvalid
	}

	width := 2
	if v != 0 {
		width = 4
	}

	return eachBox(b[r.i:], func(typ string, b []byte) error {
		if len(m.refs) >= maxItems {
			return ErrInvalid
		}
		rr := &reader{b: b}
		ref := itemRef{typ: typ}
		if v == 0 {
			ref.from = uint32(rr.u16())
		} else {
			ref.from = rr.u32()
		}
		n := int(rr.u16())
		if rr.err || n > rr.remaining()/width {
			return ErrInvalid
		}
		for range n {
			var to uint32
			if v == 0 {
				to = uint32(rr.u16())
			} else {
				to = rr.u32()
			}
			ref.to = append(ref.to, to)
		}
		if rr.err {
			return ErrInvalid
		}
		m.refs = append(m.refs, ref)

		return nil
	})
}

func (m *metaBox) parseIpco(b []byte) error {
	return eachBox(b, func(typ string, b []byte) error {
		if len(m.props) >= maxProps {
			return ErrInvalid
		}
		p := property{typ: typ}
		r := &reader{b: b}

		switch typ {
		case "ispe":
			r.fullBox()
			p.w = r.u32()
			p.h = r.u32()

		case "hvcC":
			c, err := hevc.ParseConfig(b)
			if err != nil {
				return ErrInvalid
			}
			p.hvcC = c

		case "av1C":
			p.av1C = b

		case "pixi":
			r.fullBox()
			n := int(r.u8())
			for range n {
				p.pixi = append(p.pixi, r.u8())
			}

		case "auxC":
			r.fullBox()
			p.auxC = r.cstr()

		case "irot":
			p.angle = r.u8() & 3

		case "imir":
			p.axis = r.u8() & 1

		case "clap":
			for i := range 8 {
				p.clap[i] = r.u32()
			}

		case "colr":
			switch r.str4() {
			case "nclx":
				p.colr = &colorInfo{hasNCLX: true}
				p.colr.primaries = r.u16()
				p.colr.transfer = r.u16()
				p.colr.matrix = r.u16()
				p.colr.fullRange = r.u8()>>7 != 0
			case "rICC", "prof":
				p.colr = &colorInfo{icc: b[4:]}
			}
		}

		if r.err {
			return ErrInvalid
		}
		m.props = append(m.props, p)

		return nil
	})
}

func (m *metaBox) parseIpma(b []byte) error {
	r := &reader{b: b}
	v, flags := r.fullBox()
	count := int(r.u32())
	if r.err {
		return ErrInvalid
	}

	for range count {
		var id uint32
		if v < 1 {
			id = uint32(r.u16())
		} else {
			id = r.u32()
		}
		it := m.item(id)
		if r.err || it == nil || it.associated {
			return ErrInvalid
		}
		it.associated = true

		n := int(r.u8())

		m.associations += n
		if m.associations > maxAssociations {
			return ErrInvalid
		}

		width := 1
		if flags&1 != 0 {
			width = 2
		}

		it.props = slices.Grow(it.props, min(n, r.remaining()/width))

		for range n {
			var idx int
			var essential bool
			if flags&1 != 0 {
				v := r.u16()
				idx, essential = int(v&0x7fff), v&0x8000 != 0
			} else {
				v := r.u8()
				idx, essential = int(v&0x7f), v&0x80 != 0
			}
			if r.err {
				return ErrInvalid
			}
			if idx == 0 {
				continue
			}
			it.props = append(it.props, itemProp{idx: uint16(idx - 1), essential: essential})
		}
		if r.err {
			return ErrInvalid
		}
	}

	return nil
}

// data gathers an item's extents out of the file or, for construction method 1, out of idat.
func (m *metaBox) data(it *item, src *source) ([]byte, error) {
	if it.method == 1 {
		src = &source{b: m.idat, size: uint64(len(m.idat)), left: src.left}
	} else if it.method != 0 {
		return nil, ErrInvalid
	}

	span := func(e extent) (uint64, uint64, error) {
		off, n := it.baseOffset+e.off, e.len
		if n == 0 {
			if off > src.size {
				return 0, 0, ErrInvalid
			}

			n = src.size - off
		}

		if off > src.size || n > src.size-off {
			return 0, 0, ErrInvalid
		}

		return off, n, nil
	}

	if len(it.extents) == 1 {
		off, n, err := span(it.extents[0])
		if err != nil {
			return nil, err
		}

		return src.at(off, n)
	}

	var out []byte

	for _, e := range it.extents {
		off, n, err := span(e)
		if err != nil {
			return nil, err
		}

		b, err := src.at(off, n)
		if err != nil {
			return nil, err
		}

		out = append(out, b...)
	}

	if out == nil {
		return nil, ErrInvalid
	}

	return out, nil
}

func (m *metaBox) prop(it *item, typ string) *property {
	if it == nil {
		return nil
	}
	for _, ip := range it.props {
		if p := m.propAt(ip); p != nil && p.typ == typ {
			return p
		}
	}

	return nil
}

// propAt is the property an association names, or nil when ipco holds fewer.
func (m *metaBox) propAt(ip itemProp) *property {
	if int(ip.idx) >= len(m.props) {
		return nil
	}

	return &m.props[ip.idx]
}

func (m *metaBox) refsTo(typ string, from uint32) []uint32 {
	for _, r := range m.refs {
		if r.typ == typ && r.from == from {
			return r.to
		}
	}

	return nil
}
