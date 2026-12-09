package skills

import (
	"bytes"
	"compress/flate"
	_ "embed"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"sort"
	"sync"
)

// The character tables of CPython's codecs, read from CPython 3.14 itself by the generator codecgen.py: raw DEFLATE of a stream,
// every number little endian, of "IBCS", a version byte (1) and a u16 table count, then per table a u8 name length, the name, a
// u8 kind, a u32 payload length and the payload. Kind 1 is 256 u16, what each byte decodes to. Kind 2 is a grid of two byte
// cells: a first and a last row byte, then per row a bottom and a top column byte (1 and 0 for a row with no cell) and a u16
// per column between them. Kind 3 is a u16 count of pairs, each a row byte, a column byte and two u16 characters. Kind 4 is a
// u16 count of spans, each two u32. Kind 6 is a u32 count of mappings, each a u32 code point, a u8 count and that many u32 code
// points it maps to. Kind 5 is a u32 count of names, in order of code point and then of name, each the u8
// length of the start it shares with the name before, the u8 length of the rest, the rest, and the code point less the one
// before as an unsigned LEB128 number. 0xFFFE in a cell or a byte table is no character, as in CPython's own tables
//
//go:embed charsets.bin
var charsetsData []byte

// No character, CPython's mark for a cell or byte its table leaves undefined
const noChar = 0xfffe

// A two byte character set: for each row byte from first on, the cells of its columns from the row's bottom on
type grid struct {
	first byte
	rows  []gridRow
}

type gridRow struct {
	bottom byte
	cells  []uint16
}

// The character at the row and the column, and whether there is one
func (g *grid) at(row, col byte) (rune, bool) {
	if g == nil || row < g.first || int(row-g.first) >= len(g.rows) {
		return 0, false
	}
	r := &g.rows[row-g.first]
	if col < r.bottom || int(col-r.bottom) >= len(r.cells) {
		return 0, false
	}
	c := r.cells[col-r.bottom]
	return rune(c), c != noChar
}

// Two numbers of a span table: a run of GB 18030's four byte sequences (the number of its first sequence and the character that
// sequence decodes to) or the first and the last code point of a range of ideographs
type span struct {
	a, b rune
}

// Every table of charsets.bin by what it holds
type charsetTables struct {
	// What each byte decodes to, for each single byte codec by module name
	single map[string]*[256]uint16
	// JIS X 0208, JIS X 0212, KS X 1001 and GB 2312, as rows and columns from 0x21
	jisx0208, jisx0212, ksx1001, gb2312 *grid
	// JIS X 0213 beyond JIS X 0208: plane 1 and plane 2, BMP characters and plane 2 ones by their low 16 bits
	jisx0213BMP1, jisx0213SIP1, jisx0213BMP2, jisx0213SIP2 *grid
	// The cells of JIS X 0213 plane 1 that decode to two characters
	jisx0213Pairs map[uint16][2]rune
	// The extensions, by lead and trail byte: cp932 beyond JIS X 0208, cp949 beyond KS X 1001, GBK beyond GB 2312, GB 18030's
	// two byte cells beyond GBK, cp950 beyond Big5
	cp932ext, cp949ext, gbkext, gb18030ext, cp950ext *grid
	// Big5, and Big5-HKSCS beyond the Big5 cells it keeps: BMP characters and plane 2 ones by their low 16 bits
	big5, hkscsBMP, hkscsSIP *grid
	// Johab's Hangul half, every cell whose lead byte is below 0xD8
	johabHangul *grid
	// GB 18030's four byte BMP sequences as runs of consecutive characters
	gb18030Runs []span
	// EUC-KR's make-up sequences: per byte the initial index in the low byte and the final index in the high byte, 0xFF for none
	eucKRMakeup *[256]uint16
	// The Greek of ISO 8859-7 that ISO-2022-JP-2's single shift reaches, by the byte after ESC N
	greek *[256]uint16
	// The names a \N{...} escape takes that CPython does not derive from the code point, and the ranges of the ideographs whose
	// names it derives
	names       []byte
	cjk, tangut []span
	// Nameprep as CPython's idna codec applies it, Unicode 3.2 tables of RFC 3454: B.1, mapped to nothing; B.2, case folding;
	// C.1.2, C.2.2 and C.3 to C.9, prohibited; D.1 and D.2 of bidi, right to left and left to right
	nameprepB1, nameprepProhibited, nameprepRandAL, nameprepL []span
	nameprepB2                                                map[rune][]rune
	// The NFKC of unicodedata.ucd_3_2_0 that nameprep applies: each code point's Unicode 3.2 compatibility decomposition, the
	// combining classes and composition pairs of CPython's own database, and the code points that open a pair
	nfkd32       map[rune][]rune
	ccc          map[rune]byte
	compose      map[[2]rune]rune
	composeFirst map[rune]bool
	// CRC-32 of each table's payload, by name
	sums map[string]uint32
	// Why the data did not read, nil when it did
	err error
}

var errCharsets = errors.New("the embedded codec tables are malformed")

// The tables of charsets.bin, read once on first use. Data that does not read leaves the tables it did not reach empty, so a
// codec that needs them replaces every sequence, and err says why
var charsets = sync.OnceValue(func() *charsetTables {
	t := &charsetTables{single: map[string]*[256]uint16{}, jisx0213Pairs: map[uint16][2]rune{}, sums: map[string]uint32{}}
	stream, err := io.ReadAll(flate.NewReader(bytes.NewReader(charsetsData)))
	if err != nil {
		t.err = err
		return t
	}
	t.err = t.read(stream)
	return t
})

// A reader of the stream that remembers it ran past the end
type cursor struct {
	b   []byte
	bad bool
}

func (c *cursor) take(n int) []byte {
	if c.bad || n < 0 || n > len(c.b) {
		c.bad = true
		return make([]byte, max(n, 0))
	}
	out := c.b[:n]
	c.b = c.b[n:]
	return out
}

func (c *cursor) u8() byte    { return c.take(1)[0] }
func (c *cursor) u16() uint16 { return binary.LittleEndian.Uint16(c.take(2)) }
func (c *cursor) u32() uint32 { return binary.LittleEndian.Uint32(c.take(4)) }
func (c *cursor) done() bool  { return !c.bad && len(c.b) == 0 }
func (c *cursor) u16s(n int) []uint16 {
	raw := c.take(2 * n)
	out := make([]uint16, n)
	for i := range out {
		out[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	return out
}

func (t *charsetTables) read(stream []byte) error {
	c := &cursor{b: stream}
	if string(c.take(4)) != "IBCS" || c.u8() != 1 {
		return errCharsets
	}
	for count := int(c.u16()); count > 0 && !c.bad; count-- {
		name := string(c.take(int(c.u8())))
		kind := c.u8()
		payload := c.take(int(c.u32()))
		if c.bad {
			break
		}
		t.sums[name] = crc32.ChecksumIEEE(payload)
		p := &cursor{b: payload}
		switch kind {
		case 1:
			var table [256]uint16
			copy(table[:], p.u16s(256))
			t.byteTable(name, &table)
		case 2:
			t.gridTable(name, readGrid(p))
		case 3:
			for n := int(p.u16()); n > 0 && !p.bad; n-- {
				row, col := p.u8(), p.u8()
				t.jisx0213Pairs[uint16(row)<<8|uint16(col)] = [2]rune{rune(p.u16()), rune(p.u16())}
			}
		case 4:
			spans := make([]span, p.u16())
			for i := range spans {
				spans[i] = span{rune(p.u32()), rune(p.u32())}
			}
			switch name {
			case "gb18030ranges":
				t.gb18030Runs = spans
			case "cjk_ideographs":
				t.cjk = spans
			case "tangut_ideographs":
				t.tangut = spans
			case "nameprep_b1":
				t.nameprepB1 = spans
			case "nameprep_prohibited":
				t.nameprepProhibited = spans
			case "nameprep_randal":
				t.nameprepRandAL = spans
			case "nameprep_l":
				t.nameprepL = spans
			}
		case 5:
			t.names = payload
			p.take(len(payload))
		case 6:
			maps := map[rune][]rune{}
			for n := p.u32(); n > 0 && !p.bad; n-- {
				from := rune(p.u32())
				to := make([]rune, p.u8())
				for i := range to {
					to[i] = rune(p.u32())
				}
				maps[from] = to
			}
			t.mapTable(name, maps)
		default:
			return errCharsets
		}
		if !p.done() {
			return errCharsets
		}
	}
	if !c.done() {
		return errCharsets
	}
	return nil
}

func readGrid(p *cursor) *grid {
	first, last := p.u8(), p.u8()
	g := &grid{first: first}
	for r := int(first); r <= int(last) && !p.bad; r++ {
		bottom, top := p.u8(), p.u8()
		row := gridRow{bottom: bottom}
		if top >= bottom {
			row.cells = p.u16s(int(top-bottom) + 1)
		}
		g.rows = append(g.rows, row)
	}
	return g
}

func (t *charsetTables) byteTable(name string, table *[256]uint16) {
	switch name {
	case "euckr_makeup":
		t.eucKRMakeup = table
	case "iso2022_greek":
		t.greek = table
	default:
		t.single[name] = table
	}
}

func (t *charsetTables) gridTable(name string, g *grid) {
	slot := map[string]**grid{
		"jisx0208": &t.jisx0208, "jisx0212": &t.jisx0212, "ksx1001": &t.ksx1001, "gb2312": &t.gb2312,
		"jisx0213_1_bmp": &t.jisx0213BMP1, "jisx0213_1_emp": &t.jisx0213SIP1, "jisx0213_2_bmp": &t.jisx0213BMP2,
		"jisx0213_2_emp": &t.jisx0213SIP2, "cp932ext": &t.cp932ext, "cp949ext": &t.cp949ext, "gbkext": &t.gbkext,
		"gb18030ext": &t.gb18030ext, "cp950ext": &t.cp950ext, "big5": &t.big5, "big5hkscs_bmp": &t.hkscsBMP,
		"big5hkscs_sip": &t.hkscsSIP, "johab_hangul": &t.johabHangul,
	}[name]
	if slot != nil {
		*slot = g
	}
}

func (t *charsetTables) mapTable(name string, maps map[rune][]rune) {
	switch name {
	case "nameprep_b2":
		t.nameprepB2 = maps
	case "nfkd32":
		t.nfkd32 = maps
	case "ccc":
		t.ccc = map[rune]byte{}
		for r, class := range maps {
			if len(class) == 1 {
				t.ccc[r] = byte(class[0])
			}
		}
	case "compose":
		t.compose, t.composeFirst = map[[2]rune]rune{}, map[rune]bool{}
		for composite, from := range maps {
			if len(from) == 2 {
				t.compose[[2]rune{from[0], from[1]}] = composite
				t.composeFirst[from[0]] = true
			}
		}
	}
}

// Whether a span of the sorted spans holds the code point
func inSpans(spans []span, r rune) bool {
	at := sort.Search(len(spans), func(i int) bool { return spans[i].b >= r })
	return at < len(spans) && spans[at].a <= r
}

// A single byte codec of CPython's encodings, by module: each byte through the module's decoding table, U+FFFD for a byte the
// table leaves undefined
func singleByte(module string) func([]byte) decoded {
	return func(raw []byte) decoded {
		table := charsets().single[module]
		var out []rune
		d := decoded{}
		for _, b := range raw {
			c := uint16(noChar)
			if table != nil {
				c = table[b]
			}
			if c == noChar {
				out = append(out, 0xfffd)
				d.strict = unicodeFailure
				continue
			}
			out = append(out, rune(c))
		}
		d.text = string(out)
		return d
	}
}

// Every name a \N{...} escape takes beyond the ones CPython derives, upper case, with its code point: the names of CPython's
// Unicode database and their aliases
var charNames = sync.OnceValue(func() map[string]rune {
	data := charsets().names
	p := &cursor{b: data}
	count := int(p.u32())
	names := make(map[string]rune, count)
	var prev []byte
	cp := rune(0)
	for ; count > 0 && !p.bad; count-- {
		shared, rest := int(p.u8()), int(p.u8())
		if shared > len(prev) {
			break
		}
		name := append(prev[:shared:shared], p.take(rest)...)
		var delta rune
		for shift := 0; shift < 28 && !p.bad; shift += 7 {
			b := p.u8()
			delta |= rune(b&0x7f) << shift
			if b < 0x80 {
				break
			}
		}
		cp += delta
		names[string(name)] = cp
		prev = name
	}
	return names
})
