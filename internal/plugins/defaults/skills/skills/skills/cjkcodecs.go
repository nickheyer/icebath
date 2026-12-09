package skills

import (
	"strings"
	"unicode/utf8"
)

// The state a stateful CJK decoder keeps from one sequence to the next: the ISO-2022 sets designated to G0, G1 and G2 and its
// shift flags, or whether HZ is in its GB mode
type mbState struct {
	g     [3]byte
	flags byte
	gb    bool
}

// Where a CJK decoder stops without a sequence length: too few bytes left for the sequence that starts, or CPython's internal
// codec error, which no error handler catches
const (
	tooFew = -1
	broken = -2
)

// A decoder of CPython's cjkcodecs, Modules/cjkcodecs/_codecs_*.c, over the tables: it decodes from i on until the input ends,
// returning 0, or until a sequence does not decode, returning its length in bytes, tooFew or broken, and where it starts
type mbDecoder func(t *charsetTables, st *mbState, b []byte, i int, out *strings.Builder) (int, int)

// CPython's MultibyteCodec.decode, Modules/cjkcodecs/multibytecodec.c: the decoder runs until it meets a sequence it cannot
// decode, the replace handler writes one U+FFFD for that sequence and skips its bytes, and the decoder goes on after it with
// its state kept. A sequence cut off by the end of the input is one U+FFFD for all the bytes left. CPython raises its internal
// codec error under any handler; the text here reads that sequence's three bytes as one replaced sequence and goes on
func multibyte(init func(*mbState), dec mbDecoder) func([]byte) decoded {
	return func(raw []byte) decoded {
		t := charsets()
		var st mbState
		if init != nil {
			init(&st)
		}
		var out strings.Builder
		out.Grow(len(raw))
		d := decoded{}
		for i := 0; i < len(raw); {
			r, at := dec(t, &st, raw, i, &out)
			i = at
			if r == 0 {
				break
			}
			out.WriteRune(utf8.RuneError)
			switch r {
			case tooFew:
				i = len(raw)
			case broken:
				if d.strict == noFailure {
					d.strict = internalFailure
				}
				d.replace = internalFailure
				i = min(i+3, len(raw))
			default:
				i = min(i+r, len(raw))
			}
			if d.strict == noFailure {
				d.strict = unicodeFailure
			}
		}
		d.text = out.String()
		return d
	}
}

// EUC-JP: ASCII, JIS X 0201 katakana after 0x8E, JIS X 0212 after 0x8F, JIS X 0208 with its 0x2140 as U+FF3C
func (t *charsetTables) eucJP(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		switch {
		case c < 0x80:
			out.WriteByte(c)
			i++
		case c == 0x8e:
			if n-i < 2 {
				return tooFew, i
			}
			c2 := b[i+1]
			if c2 < 0xa1 || c2 > 0xdf {
				return 1, i
			}
			out.WriteRune(0xfec0 + rune(c2))
			i += 2
		case c == 0x8f:
			if n-i < 3 {
				return tooFew, i
			}
			v, ok := t.jisx0212.at(b[i+1]^0x80, b[i+2]^0x80)
			if !ok {
				return 1, i
			}
			out.WriteRune(v)
			i += 3
		default:
			if n-i < 2 {
				return tooFew, i
			}
			c2 := b[i+1]
			if c == 0xa1 && c2 == 0xc0 {
				out.WriteRune(0xff3c)
			} else {
				v, ok := t.jisx0208.at(c^0x80, c2^0x80)
				if !ok {
					return 1, i
				}
				out.WriteRune(v)
			}
			i += 2
		}
	}
	return 0, i
}

// Row and column of JIS X 0208 a Shift_JIS lead byte and a trail byte in range give
func sjisCell(c, c2 byte) (byte, byte) {
	c1 := c - 0x81
	if c >= 0xe0 {
		c1 = c - 0xc1
	}
	t2 := c2 - 0x40
	if c2 >= 0x80 {
		t2 = c2 - 0x41
	}
	if t2 < 0x5e {
		return 2*c1 + 0x21, t2 + 0x21
	}
	return 2*c1 + 1 + 0x21, t2 - 0x5e + 0x21
}

// Whether a Shift_JIS trail byte is out of range
func sjisTrailBad(c2 byte) bool {
	return c2 < 0x40 || c2 > 0x7e && c2 < 0x80 || c2 > 0xfc
}

// Shift_JIS: ASCII, JIS X 0201 katakana, JIS X 0208 with its 0x2140 as U+FF3C
func (t *charsetTables) shiftJIS(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		switch {
		case c < 0x80:
			out.WriteByte(c)
			i++
		case c >= 0xa1 && c <= 0xdf:
			out.WriteRune(0xfec0 + rune(c))
			i++
		case c >= 0x81 && c <= 0x9f, c >= 0xe0 && c <= 0xea:
			if n-i < 2 {
				return tooFew, i
			}
			c2 := b[i+1]
			if sjisTrailBad(c2) {
				return 1, i
			}
			row, col := sjisCell(c, c2)
			if row == 0x21 && col == 0x40 {
				out.WriteRune(0xff3c)
			} else {
				v, ok := t.jisx0208.at(row, col)
				if !ok {
					return 1, i
				}
				out.WriteRune(v)
			}
			i += 2
		default:
			return 1, i
		}
	}
	return 0, i
}

// Windows code page 932: bytes to 0x80 as themselves, half width katakana with 0xA0 as U+F8F0, 0xFD to 0xFF as U+F8F1 to
// U+F8F3, the extensions of Windows before JIS X 0208, and the user defined rows 0xF0 to 0xF9 as private use characters
func (t *charsetTables) cp932(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		switch {
		case c < 0x80:
			out.WriteByte(c)
			i++
			continue
		case c == 0x80:
			out.WriteRune(0x80)
			i++
			continue
		case c == 0xa0:
			out.WriteRune(0xf8f0)
			i++
			continue
		case c > 0xa0 && c <= 0xdf:
			out.WriteRune(0xfec0 + rune(c))
			i++
			continue
		case c >= 0xfd:
			out.WriteRune(0xf8f1 - 0xfd + rune(c))
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		c2 := b[i+1]
		if v, ok := t.cp932ext.at(c, c2); ok {
			out.WriteRune(v)
		} else if c >= 0x81 && c <= 0x9f || c >= 0xe0 && c <= 0xea {
			if sjisTrailBad(c2) {
				return 1, i
			}
			v, ok := t.jisx0208.at(sjisCell(c, c2))
			if !ok {
				return 1, i
			}
			out.WriteRune(v)
		} else if c >= 0xf0 && c <= 0xf9 {
			if c2 < 0x40 || c2 > 0x7e && c2 < 0x80 || c2 > 0xfc {
				return 1, i
			}
			col := rune(c2) - 0x40
			if c2 >= 0x80 {
				col = rune(c2) - 0x41
			}
			out.WriteRune(0xe000 + 188*rune(c-0xf0) + col)
		} else {
			return 1, i
		}
		i += 2
	}
	return 0, i
}

// The ten cells of JIS X 0213 plane 1 that JIS X 0213:2000 left unassigned, which euc_jisx0213, shift_jisx0213 and
// ISO-2022-JP-3 refuse
func jisx0213Unassigned2000(c1, c2 byte) bool {
	switch uint16(c1)<<8 | uint16(c2) {
	case 0x2e21, 0x2f7e, 0x4f54, 0x4f7e, 0x7427, 0x7e7a, 0x7e7b, 0x7e7c, 0x7e7d, 0x7e7e:
		return true
	}
	return false
}

// JIS X 0208, then JIS X 0213 plane 1, at the cell: the characters it decodes to, and whether there are any
func (t *charsetTables) jisx0213Plane1(c1, c2 byte) (rune, rune, bool) {
	if v, ok := t.jisx0208.at(c1, c2); ok {
		return v, -1, true
	}
	if v, ok := t.jisx0213BMP1.at(c1, c2); ok {
		return v, -1, true
	}
	if v, ok := t.jisx0213SIP1.at(c1, c2); ok {
		return 0x20000 | v, -1, true
	}
	if p, ok := t.jisx0213Pairs[uint16(c1)<<8|uint16(c2)]; ok {
		return p[0], p[1], true
	}
	return 0, -1, false
}

// JIS X 0213 plane 2 at the cell
func (t *charsetTables) jisx0213Plane2(c1, c2 byte) (rune, bool) {
	if v, ok := t.jisx0213BMP2.at(c1, c2); ok {
		return v, true
	}
	if v, ok := t.jisx0213SIP2.at(c1, c2); ok {
		return 0x20000 | v, true
	}
	return 0, false
}

// Writes one character, or two where second is not -1
func writePair(out *strings.Builder, first, second rune) {
	out.WriteRune(first)
	if second >= 0 {
		out.WriteRune(second)
	}
}

// EUC-JIS-2004, or euc_jisx0213 for the year 2000: EUC-JP's layout over JIS X 0213, its plane 2 before JIS X 0212 after 0x8F
func eucJIS2004(year int) mbDecoder {
	return func(t *charsetTables, st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
		for n := len(b); i < n; {
			c := b[i]
			switch {
			case c < 0x80:
				out.WriteByte(c)
				i++
			case c == 0x8e:
				if n-i < 2 {
					return tooFew, i
				}
				c2 := b[i+1]
				if c2 < 0xa1 || c2 > 0xdf {
					return 1, i
				}
				out.WriteRune(0xfec0 + rune(c2))
				i += 2
			case c == 0x8f:
				if n-i < 3 {
					return tooFew, i
				}
				c2, c3 := b[i+1]^0x80, b[i+2]^0x80
				if year == 2000 && c2 == 0x7d && c3 == 0x3b {
					out.WriteRune(0x9b1d)
				} else if v, ok := t.jisx0213Plane2(c2, c3); ok {
					out.WriteRune(v)
				} else if v, ok := t.jisx0212.at(c2, c3); ok {
					out.WriteRune(v)
				} else {
					return 1, i
				}
				i += 3
			default:
				if n-i < 2 {
					return tooFew, i
				}
				c1, c2 := c^0x80, b[i+1]^0x80
				if year == 2000 && jisx0213Unassigned2000(c1, c2) {
					return 2, i
				}
				switch {
				case c1 == 0x21 && c2 == 0x40:
					out.WriteRune(0xff3c)
				case c1 == 0x22 && c2 == 0x32:
					out.WriteRune(0xff5e)
				default:
					first, second, ok := t.jisx0213Plane1(c1, c2)
					if !ok {
						return 1, i
					}
					writePair(out, first, second)
				}
				i += 2
			}
		}
		return 0, i
	}
}

// Shift_JIS-2004, or shift_jisx0213 for the year 2000: JIS X 0201 with 0x5C as U+00A5 and 0x7E as U+203E, and Shift_JIS's
// layout over JIS X 0213 plane 1 and, from lead row 0x5E on, plane 2
func shiftJIS2004(year int) mbDecoder {
	return func(t *charsetTables, st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
		for n := len(b); i < n; {
			c := b[i]
			switch {
			case c < 0x80:
				switch c {
				case 0x5c:
					out.WriteRune(0xa5)
				case 0x7e:
					out.WriteRune(0x203e)
				default:
					out.WriteByte(c)
				}
				i++
			case c >= 0xa1 && c <= 0xdf:
				out.WriteRune(0xfec0 + rune(c))
				i++
			case c >= 0x81 && c <= 0x9f, c >= 0xe0 && c <= 0xfc:
				if n-i < 2 {
					return tooFew, i
				}
				c2 := b[i+1]
				if sjisTrailBad(c2) {
					return 1, i
				}
				c1 := c - 0x81
				if c >= 0xe0 {
					c1 = c - 0xc1
				}
				t2 := c2 - 0x40
				if c2 >= 0x80 {
					t2 = c2 - 0x41
				}
				c1 *= 2
				if t2 >= 0x5e {
					c1++
					t2 -= 0x5e
				}
				t2 += 0x21
				if c1 < 0x5e {
					c1 += 0x21
					if year == 2000 && jisx0213Unassigned2000(c1, t2) {
						return 2, i
					}
					first, second, ok := t.jisx0213Plane1(c1, t2)
					if !ok {
						return 1, i
					}
					writePair(out, first, second)
				} else {
					switch {
					case c1 >= 0x67:
						c1 += 0x07
					case c1 >= 0x63 || c1 == 0x5f:
						c1 -= 0x37
					default:
						c1 -= 0x3d
					}
					if year == 2000 && c1 == 0x7d && t2 == 0x3b {
						out.WriteRune(0x9b1d)
					} else if v, ok := t.jisx0213Plane2(c1, t2); ok {
						out.WriteRune(v)
					} else {
						return 1, i
					}
				}
				i += 2
			default:
				return 1, i
			}
		}
		return 0, i
	}
}

// EUC-KR: ASCII, KS X 1001, and the eight byte make-up sequences of KS X 1001:1998 that spell a Hangul syllable from its
// letters
func (t *charsetTables) eucKR(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		if c == 0xa4 && b[i+1] == 0xd4 {
			if n-i < 8 {
				return tooFew, i
			}
			if b[i+2] != 0xa4 || b[i+4] != 0xa4 || b[i+6] != 0xa4 || t.eucKRMakeup == nil {
				return 1, i
			}
			cho := t.eucKRMakeup[b[i+3]] & 0xff
			jung := uint16(0xff)
			if y := b[i+5]; y >= 0xbf && y <= 0xd3 {
				jung = uint16(y - 0xbf)
			}
			jong := t.eucKRMakeup[b[i+7]] >> 8
			if cho == 0xff || jung == 0xff || jong == 0xff {
				return 1, i
			}
			out.WriteRune(0xac00 + rune(cho)*588 + rune(jung)*28 + rune(jong))
			i += 8
			continue
		}
		v, ok := t.ksx1001.at(c^0x80, b[i+1]^0x80)
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// Windows code page 949, Unified Hangul Code: KS X 1001 and its extensions
func (t *charsetTables) cp949(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		v, ok := t.ksx1001.at(c^0x80, b[i+1]^0x80)
		if !ok {
			v, ok = t.cp949ext.at(c, b[i+1])
		}
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// Johab: Hangul by its letters under lead bytes 0x84 to 0xD3, and the rest of KS X 1001 moved to leads 0xD9 to 0xF9
func (t *charsetTables) johab(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		c2 := b[i+1]
		if c < 0xd8 {
			v, ok := t.johabHangul.at(c, c2)
			if !ok {
				return 1, i
			}
			out.WriteRune(v)
			i += 2
			continue
		}
		if c == 0xdf || c > 0xf9 || c2 < 0x31 || c2 >= 0x80 && c2 < 0x91 || c2&0x7f == 0x7f || c == 0xda && c2 >= 0xa1 && c2 <= 0xd3 {
			return 1, i
		}
		// Byte arithmetic, wrapping as CPython's unsigned char does: lead 0xD8 lands on a row KS X 1001 does not have
		t1 := byte(2*int(c) - 0x197)
		if c < 0xe0 {
			t1 = byte(2 * (int(c) - 0xd9))
		}
		t2 := c2 - 0x31
		if c2 >= 0x91 {
			t2 = c2 - 0x43
		}
		if t2 < 0x5e {
			t1 += 0x21
		} else {
			t1 += 0x22
			t2 -= 0x5e
		}
		v, ok := t.ksx1001.at(t1, t2+0x21)
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// GB 2312 in EUC-CN: ASCII and the two byte cells with both bytes from 0xA1
func (t *charsetTables) gb2312Decoder(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		v, ok := t.gb2312.at(c^0x80, b[i+1]^0x80)
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// A GBK cell: three cells GBK maps apart from GB 2312, GB 2312, then GBK's extensions
func (t *charsetTables) gbkCell(c, c2 byte) (rune, bool) {
	switch {
	case c == 0xa1 && c2 == 0xaa:
		return 0x2014, true
	case c == 0xa8 && c2 == 0x44:
		return 0x2015, true
	case c == 0xa1 && c2 == 0xa4:
		return 0xb7, true
	}
	if v, ok := t.gb2312.at(c^0x80, c2^0x80); ok {
		return v, true
	}
	return t.gbkext.at(c, c2)
}

// GBK
func (t *charsetTables) gbk(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		v, ok := t.gbkCell(c, b[i+1])
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// GB 18030: GBK and its own two byte cells, and four byte sequences for the rest of the BMP, through runs, and for planes 1 to
// 16, counted from 0x90308130
func (t *charsetTables) gb18030(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		c2 := b[i+1]
		if c2 >= 0x30 && c2 <= 0x39 {
			if n-i < 4 {
				return tooFew, i
			}
			c3, c4 := b[i+2], b[i+3]
			if c < 0x81 || c > 0xfe || c3 < 0x81 || c3 > 0xfe || c4 < 0x30 || c4 > 0x39 {
				return 1, i
			}
			lead, second, third, fourth := rune(c-0x81), rune(c2-0x30), rune(c3-0x81), rune(c4-0x30)
			if lead < 4 {
				if lseq := (lead*10+second)*1260 + third*10 + fourth; lseq < 39420 {
					runs := t.gb18030Runs
					if len(runs) == 0 {
						return 1, i
					}
					k := 0
					for k+1 < len(runs) && lseq >= runs[k+1].a {
						k++
					}
					out.WriteRune(runs[k].b + lseq - runs[k].a)
					i += 4
					continue
				}
			} else if lead >= 15 {
				if lseq := 0x10000 + ((lead-15)*10+second)*1260 + third*10 + fourth; lseq <= 0x10ffff {
					out.WriteRune(lseq)
					i += 4
					continue
				}
			}
			return 1, i
		}
		v, ok := t.gbkCell(c, c2)
		if !ok {
			v, ok = t.gb18030ext.at(c, c2)
		}
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// Big5
func (t *charsetTables) big5Decoder(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		v, ok := t.big5.at(c, b[i+1])
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// Windows code page 950: its extensions before Big5
func (t *charsetTables) cp950(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		v, ok := t.cp950ext.at(c, b[i+1])
		if !ok {
			v, ok = t.big5.at(c, b[i+1])
		}
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}

// Big5-HKSCS: Big5 outside the rows 0xC6A1 to 0xC8FE that HKSCS takes over, then HKSCS, and four cells that decode to a letter
// and a combining mark
func (t *charsetTables) big5HKSCS(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		c2 := b[i+1]
		if c < 0xc6 || c > 0xc8 || c < 0xc7 && c2 < 0xa1 {
			if v, ok := t.big5.at(c, c2); ok {
				out.WriteRune(v)
				i += 2
				continue
			}
		}
		if v, ok := t.hkscsBMP.at(c, c2); ok {
			out.WriteRune(v)
		} else if v, ok := t.hkscsSIP.at(c, c2); ok {
			out.WriteRune(0x20000 | v)
		} else {
			switch uint16(c)<<8 | uint16(c2) {
			case 0x8862:
				writePair(out, 0xca, 0x304)
			case 0x8864:
				writePair(out, 0xca, 0x30c)
			case 0x88a3:
				writePair(out, 0xea, 0x304)
			case 0x88a5:
				writePair(out, 0xea, 0x30c)
			default:
				return 1, i
			}
		}
		i += 2
	}
	return 0, i
}

// HZ: ASCII until ~{ and GB 2312 by its seven bit cells until ~}; ~~ is a tilde and ~ before a line feed joins the lines, in
// ASCII mode only
func (t *charsetTables) hz(st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	for n := len(b); i < n; {
		c := b[i]
		if c == '~' {
			if n-i < 2 {
				return tooFew, i
			}
			switch c2 := b[i+1]; {
			case c2 == '~' && !st.gb:
				out.WriteByte('~')
			case c2 == '{' && !st.gb:
				st.gb = true
			case c2 == '\n' && !st.gb:
			case c2 == '}' && st.gb:
				st.gb = false
			default:
				return 1, i
			}
			i += 2
			continue
		}
		if c&0x80 != 0 {
			return 1, i
		}
		if !st.gb {
			out.WriteByte(c)
			i++
			continue
		}
		if n-i < 2 {
			return tooFew, i
		}
		v, ok := t.gb2312.at(c, b[i+1])
		if !ok {
			return 1, i
		}
		out.WriteRune(v)
		i += 2
	}
	return 0, i
}
