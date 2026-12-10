package skills

import (
	"strings"
)

// CPython ISO-2022 codecs (Modules/cjkcodecs/_codecs_iso2022.c): escape sequences designate G0/G1/G2 character sets,
// SO/SI shift between G0 and G1, newlines reset shifts to G0, and ISO-2022-JP-2 ESC N reads one character from G2.

// Control bytes and charset markers; DBCS sets carry the high bit on their marker byte.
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

// isoSet describes a designated character set; multi-rune mappings pack the first rune in the upper bits.
type isoSet struct {
	mark   byte
	width  int
	decode func(t *charsetTables, d []byte) rune
}

// isoConfig configures an ISO-2022 codec variant.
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

// isoJISX0201Roman decodes JIS X 0201 Roman (ASCII with 0x5C -> U+00A5 and 0x7E -> U+203E).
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

// isoJISX0201Kana decodes 7-bit JIS X 0201 katakana.
func isoJISX0201Kana(t *charsetTables, d []byte) rune {
	if c := d[0] ^ 0x80; c >= 0xa1 && c <= 0xdf {
		return 0xfec0 + rune(c)
	}
	return isoUnmappable
}

// isoNone rejects G0 use for charsets that CPython only designates to G2.
func isoNone(t *charsetTables, d []byte) rune {
	return isoUnmappable
}

// isoJISX0213Plane1 decodes JIS X 0213 plane 1 for ISO-2022-JP-2004 (or year=2000 for ISO-2022-JP-3).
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

// isoConfigs maps the seven ISO-2022 module names to their configurations.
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

// set returns the isoSet matching mark.
func (c isoConfig) set(mark byte) (isoSet, bool) {
	for _, s := range c.sets {
		if s.mark == mark {
			return s, true
		}
	}
	return isoSet{}, false
}

// isoEscEnd reports whether c terminates an ISO-2022 escape sequence (A-Z or @).
func isoEscEnd(c byte) bool {
	return c >= 'A' && c <= 'Z' || c == '@'
}

// isoInit resets decoder state to ASCII in G0/G1/G2 with no active shifts.
func isoInit(st *mbState) {
	st.g = [3]byte{isoASCII, isoASCII, isoASCII}
	st.flags = 0
}

// escape parses an ISO-2022 designation sequence at i, returning (0, next) on success or (len/reason, i) on error.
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

// singleShift decodes ESC N from G2; ESC . J (JIS X 0201 Roman) triggers CPython's internal codec error.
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

// decoder returns an mbDecoder for this ISO-2022 configuration.
func (c isoConfig) decoder() mbDecoder {
	return func(t *charsetTables, st *mbState, b []byte, i int, out *strings.Builder) (int, int) {
		for n := len(b); i < n; {
			ch := b[i]
			if st.flags&isoThroughout != 0 {
				// After an unrecognized ESC sequence, pass bytes through as Latin-1 until a sequence terminator.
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
