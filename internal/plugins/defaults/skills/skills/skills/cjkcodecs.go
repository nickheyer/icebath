package skills

import (
	"strings"
	"unicode/utf8"
)

// mbState tracks shift and designation state for stateful CJK decoders (ISO-2022 G0/G1/G2 designations and flags, or HZ GB mode).
type mbState struct {
	g     [3]byte
	flags byte
	gb    bool
}

// Decoder stop reasons: truncated trailing sequence or an unrecoverable CPython internal codec error.
const (
	tooFew = -1
	broken = -2
)

// mbDecoder decodes b from index i into out, returning (0, end) on completion or (len/reason, offset) on an invalid sequence.
type mbDecoder func(t *charsetTables, st *mbState, b []byte, i int, out *strings.Builder) (int, int)

// multibyte wraps a CJK decoder following CPython's MultibyteCodec.decode with replace error handling,
// preserving decoder state across invalid sequences.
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

// eucJP decodes EUC-JP (ASCII, JIS X 0201 katakana, JIS X 0212, and JIS X 0208 with 0x2140 mapped to U+FF3C).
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

// sjisCell maps a Shift_JIS lead and trail byte to a JIS X 0208 row and column.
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

// sjisTrailBad reports whether c2 is outside the valid Shift_JIS trail-byte range.
func sjisTrailBad(c2 byte) bool {
	return c2 < 0x40 || c2 > 0x7e && c2 < 0x80 || c2 > 0xfc
}

// shiftJIS decodes Shift_JIS (ASCII, JIS X 0201 katakana, and JIS X 0208 with 0x2140 mapped to U+FF3C).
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

// cp932 decodes Windows code page 932 (ASCII, 0x80, katakana, 0xA0/0xFD-0xFF private mappings, Windows extensions, JIS X 0208, and user-defined rows 0xF0-0xF9).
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

// jisx0213Unassigned2000 reports whether (c1, c2) is one of the 10 JIS X 0213:2000 unassigned cells rejected by 2000-era codecs.
func jisx0213Unassigned2000(c1, c2 byte) bool {
	switch uint16(c1)<<8 | uint16(c2) {
	case 0x2e21, 0x2f7e, 0x4f54, 0x4f7e, 0x7427, 0x7e7a, 0x7e7b, 0x7e7c, 0x7e7d, 0x7e7e:
		return true
	}
	return false
}

// jisx0213Plane1 looks up (c1, c2) in JIS X 0208 and JIS X 0213 plane 1, returning up to two runes.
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

// jisx0213Plane2 looks up (c1, c2) in JIS X 0213 plane 2.
func (t *charsetTables) jisx0213Plane2(c1, c2 byte) (rune, bool) {
	if v, ok := t.jisx0213BMP2.at(c1, c2); ok {
		return v, true
	}
	if v, ok := t.jisx0213SIP2.at(c1, c2); ok {
		return 0x20000 | v, true
	}
	return 0, false
}

// writePair writes first, plus second if second >= 0.
func writePair(out *strings.Builder, first, second rune) {
	out.WriteRune(first)
	if second >= 0 {
		out.WriteRune(second)
	}
}

// eucJIS2004 decodes EUC-JIS-2004 (or euc_jisx0213 for year=2000).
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

// shiftJIS2004 decodes Shift_JIS-2004 (or shift_jisx0213 for year=2000).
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

// eucKR decodes EUC-KR (ASCII, KS X 1001, and eight-byte KS X 1001:1998 Hangul makeup sequences).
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

// cp949 decodes Windows code page 949 (Unified Hangul Code: KS X 1001 and extensions).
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

// johab decodes Johab (Hangul syllables under 0x84-0xD3 and KS X 1001 remapped under 0xD9-0xF9).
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
		// Unsigned byte arithmetic matches CPython: lead 0xD8 wraps to an invalid KS X 1001 row.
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

// gb2312Decoder decodes EUC-CN (ASCII and two-byte GB 2312 cells).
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

// gbkCell resolves a two-byte GBK cell across overrides, GB 2312, and GBK extensions.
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

// gb18030 decodes GB 18030 (GBK, two-byte extensions, and four-byte BMP and astral code point sequences).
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

// cp950 decodes Windows code page 950 (cp950 extensions before Big5).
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

// big5HKSCS decodes Big5-HKSCS (Big5 outside HKSCS rows 0xC6A1-0xC8FE, HKSCS tables, and four combining-mark pairs).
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

// hz decodes HZ (ASCII until ~{, 7-bit GB 2312 until ~}, ~~ for literal ~, and ~\n line joining in ASCII mode).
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
