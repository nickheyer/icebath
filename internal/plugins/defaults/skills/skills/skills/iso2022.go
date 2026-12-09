package skills

import (
	"strings"
)

// CPython's ISO-2022 codecs, Modules/cjkcodecs/_codecs_iso2022.c: escape sequences designate a character set to G0, G1 or G2,
// SO and SI shift between G0 and G1 where the codec shifts, a line feed shifts back to G0, and ISO-2022-JP-2's ESC N takes
// one character from G2

// Control bytes and character set marks: a set of two byte characters carries the high bit on its final byte
const (
	isoESC         = 0x1b
	isoSO          = 0x0e
	isoSI          = 0x0f
	isoDBCS        = 0x80
	isoASCII       = 'B'
	isoLatin1      = 'A'
	isoGreek       = 'F'
	isoShifted     = 0x01
	isoThroughout  = 0x02
	isoNoShift     = 0x01
	isoUseG2       = 0x02
	isoJISX0208Ext = 0x04
	isoUnmappable  = 0xffff
)

// A character set a codec designates: its mark, its width in bytes, and what a character of it decodes to, isoUnmappable for
// none and a pair as the first character above the second's 16 bits
type isoSet struct {
	mark   byte
	width  int
	decode func(t *charsetTables, d []byte) rune
}

// An ISO-2022 codec: its flags and the sets it designates
type isoConfig struct {
	flags byte
	sets  []isoSet
}

func isoTable(g func(t *charsetTables) *grid) func(t *charsetTables, d []byte) rune {
	return func(t *charsetTables, d []byte) rune {
		if v, ok := g(t).at(d[0], d[1]); ok {
			return v
		}
		return isoUnmappable
	}
}

func isoJISX0208(t *charsetTables, d []byte) rune {
	if d[0] == 0x21 && d[1] == 0x40 {
		return 0xff3c
	}
	if v, ok := t.jisx0208.at(d[0], d[1]); ok {
		return v
	}
	return isoUnmappable
}

// JIS X 0201 Roman: ASCII with 0x5C as U+00A5 and 0x7E as U+203E
func isoJISX0201Roman(t *charsetTables, d []byte) rune {
	switch c := d[0]; {
	case c == 0x5c:
		return 0xa5
	case c == 0x7e:
		return 0x203e
	case c < 0x80:
		return rune(c)
	}
	return isoUnmappable
}

// JIS X 0201 katakana, by the seven bit byte
func isoJISX0201Kana(t *charsetTables, d []byte) rune {
	if c := d[0] ^ 0x80; c >= 0xa1 && c <= 0xdf {
		return 0xfec0 + rune(c)
	}
	return isoUnmappable
}

// A set CPython designates to G2 only, which decodes nothing in G0
func isoNone(t *charsetTables, d []byte) rune {
	return isoUnmappable
}

// JIS X 0213 plane 1 as ISO-2022-JP-2004 reads it, or ISO-2022-JP-3 for the year 2000
func isoJISX0213Plane1(year int) func(t *charsetTables, d []byte) rune {
	return func(t *charsetTables, d []byte) rune {
		c1, c2 := d[0], d[1]
		if year == 2000 && jisx0213Unassigned2000(c1, c2) {
			return isoUnmappable
		}
		if c1 == 0x21 && c2 == 0x40 {
			return 0xff3c
		}
		first, second, ok := t.jisx0213Plane1(c1, c2)
		switch {
		case !ok:
			return isoUnmappable
		case second >= 0:
			return first<<16 | second
		}
		return first
	}
}

func isoJISX0213Plane2(t *charsetTables, d []byte) rune {
	if v, ok := t.jisx0213Plane2(d[0], d[1]); ok {
		return v
	}
	return isoUnmappable
}

var (
	isoSetJISX0208    = isoSet{'B' | isoDBCS, 2, isoJISX0208}
	isoSetJISX0208Old = isoSet{'@' | isoDBCS, 2, isoJISX0208}
	isoSetJISX0212    = isoSet{'D' | isoDBCS, 2, isoTable(func(t *charsetTables) *grid { return t.jisx0212 })}
	isoSetKSX1001     = isoSet{'C' | isoDBCS, 2, isoTable(func(t *charsetTables) *grid { return t.ksx1001 })}
	isoSetGB2312      = isoSet{'A' | isoDBCS, 2, isoTable(func(t *charsetTables) *grid { return t.gb2312 })}
	isoSetRoman       = isoSet{'J', 1, isoJISX0201Roman}
	isoSetKana        = isoSet{'I', 1, isoJISX0201Kana}
	isoSetPlane2      = isoSet{'P' | isoDBCS, 2, isoJISX0213Plane2}
)

// The seven ISO-2022 codecs by module name
var isoConfigs = map[string]isoConfig{
	"iso2022_kr":   {0, []isoSet{isoSetKSX1001}},
	"iso2022_jp":   {isoNoShift | isoJISX0208Ext, []isoSet{isoSetJISX0208, isoSetRoman, isoSetJISX0208Old}},
	"iso2022_jp_1": {isoNoShift | isoJISX0208Ext, []isoSet{isoSetJISX0208, isoSetJISX0212, isoSetRoman, isoSetJISX0208Old}},
	"iso2022_jp_2": {isoNoShift | isoUseG2 | isoJISX0208Ext, []isoSet{isoSetJISX0208, isoSetJISX0212, isoSetKSX1001, isoSetGB2312,
		isoSetRoman, isoSetJISX0208Old, {isoLatin1, 1, isoNone}, {isoGreek, 1, isoNone}}},
	"iso2022_jp_2004": {isoNoShift | isoJISX0208Ext, []isoSet{{'Q' | isoDBCS, 2, isoJISX0213Plane1(2004)}, isoSetJISX0208,
		isoSetPlane2}},
	"iso2022_jp_3": {isoNoShift | isoJISX0208Ext, []isoSet{{'O' | isoDBCS, 2, isoJISX0213Plane1(2000)}, isoSetJISX0208,
		isoSetPlane2}},
	"iso2022_jp_ext": {isoNoShift | isoJISX0208Ext, []isoSet{isoSetJISX0208, isoSetJISX0212, isoSetRoman, isoSetKana,
		isoSetJISX0208Old}},
}

// The set the codec designates with the mark
func (c isoConfig) set(mark byte) (isoSet, bool) {
	for _, s := range c.sets {
		if s.mark == mark {
			return s, true
		}
	}
	return isoSet{}, false
}

// Whether a byte ends an escape sequence: a capital letter or @
func isoEscEnd(c byte) bool {
	return c >= 'A' && c <= 'Z' || c == '@'
}

// A fresh decoder: G0, G1 and G2 hold ASCII and nothing is shifted
func isoInit(st *mbState) {
	st.g = [3]byte{isoASCII, isoASCII, isoASCII}
	st.flags = 0
}

// The escape sequence at i: it designates a set, or does not decode, giving its length, or is cut off by the end
func (c isoConfig) escape(st *mbState, b []byte, i int) (int, int) {
	n := len(b) - i
	esclen := 0
	for k := 1; k < 16; k++ {
		if k >= n {
			return tooFew, i
		}
		if isoEscEnd(b[i+k]) {
			esclen = k + 1
			break
		}
		if c.flags&isoJISX0208Ext != 0 && k+1 < n && b[i+k] == '&' && b[i+k+1] == '@' {
			k += 2
		}
	}
	var charset byte
	g := 0
	switch esclen {
	case 0:
		return 1, i
	case 3:
		switch {
		case b[i+1] == '$':
			charset = b[i+2] | isoDBCS
		case b[i+1] == '(':
			charset = b[i+2]
		case b[i+1] == ')':
			charset, g = b[i+2], 1
		case c.flags&isoUseG2 != 0 && b[i+1] == '.':
			charset, g = b[i+2], 2
		default:
			return 3, i
		}
	case 4:
		if b[i+1] != '$' {
			return 4, i
		}
		charset = b[i+3] | isoDBCS
		switch b[i+2] {
		case '(':
		case ')':
			g = 1
		default:
			return 4, i
		}
	case 6:
		if c.flags&isoJISX0208Ext == 0 || b[i+3] != isoESC || b[i+4] != '$' || b[i+5] != 'B' {
			return 6, i
		}
		charset = 'B' | isoDBCS
	default:
		return esclen, i
	}
	if _, ok := c.set(charset); !ok && charset != isoASCII {
		return esclen, i
	}
	st.g[g] = charset
	return 0, i + esclen
}

// ESC N and the byte it takes from G2. CPython has no rule for a G2 that holds JIS X 0201 Roman, which ESC . J designates:
// that is its internal codec error
func (c isoConfig) singleShift(t *charsetTables, st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
	ch := b[i+2]
	switch st.g[2] {
	case isoLatin1:
		if ch >= 0x80 {
			return 3, i
		}
		out.WriteRune(rune(ch) + 0x80)
	case isoGreek:
		v := uint16(noChar)
		if t.greek != nil {
			v = t.greek[ch]
		}
		if v == noChar {
			return 3, i
		}
		out.WriteRune(rune(v))
	case isoASCII:
		if ch&0x80 != 0 {
			return 3, i
		}
		out.WriteByte(ch)
	default:
		return broken, i
	}
	return 0, i + 3
}

// The decoder of the codec
func (c isoConfig) decoder() mbDecoder {
	return func(t *charsetTables, st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
		for n := len(b); i < n; {
			ch := b[i]
			if st.flags&isoThroughout != 0 {
				// After ESC and a byte that opens no sequence the codec knows, bytes read as Latin-1 up to one that ends a sequence
				out.WriteRune(rune(ch))
				i++
				if isoEscEnd(ch) {
					st.flags &^= isoThroughout
				}
				continue
			}
			switch {
			case ch == isoESC:
				if n-i < 2 {
					return tooFew, i
				}
				var r int
				switch c2 := b[i+1]; {
				case c2 == '(' || c2 == ')' || c2 == '$' || c2 == '.' || c2 == '&':
					r, i = c.escape(st, b, i)
				case c.flags&isoUseG2 != 0 && c2 == 'N':
					if n-i < 3 {
						return tooFew, i
					}
					r, i = c.singleShift(t, st, b, i, out)
				default:
					out.WriteByte(isoESC)
					st.flags |= isoThroughout
					i++
				}
				if r != 0 {
					return r, i
				}
			case ch == isoSI && c.flags&isoNoShift == 0:
				st.flags &^= isoShifted
				i++
			case ch == isoSO && c.flags&isoNoShift == 0:
				st.flags |= isoShifted
				i++
			case ch == '\n':
				st.flags &^= isoShifted
				out.WriteByte('\n')
				i++
			case ch < 0x20:
				out.WriteByte(ch)
				i++
			case ch >= 0x80:
				return 1, i
			default:
				charset := st.g[0]
				if st.flags&isoShifted != 0 {
					charset = st.g[1]
				}
				if charset == isoASCII {
					out.WriteByte(ch)
					i++
					continue
				}
				set, ok := c.set(charset)
				if !ok {
					return 1, i
				}
				if n-i < set.width {
					return tooFew, i
				}
				v := set.decode(t, b[i:i+set.width])
				if v == isoUnmappable {
					return set.width, i
				}
				if v < 0x30000 {
					out.WriteRune(v)
				} else {
					writePair(out, v>>16, v&0xffff)
				}
				i += set.width
			}
		}
		return 0, i
	}
}
