package skills

import (
	"bytes"
	"math/big"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// codecKind describes how a scan handles a Python coding declaration.
type codecKind uint8

const (
	// utf-8 or utf-8-sig, already handled by the UTF-8 view.
	unicodeCodec codecKind = iota
	// Non-text or undefined codec rejected by CPython.
	refusedCodec
	// Codec decoded with CPython semantics.
	decodedCodec
)

// failure represents an error raised by CPython while decoding.
type failure uint8

const (
	// No error.
	noFailure failure = iota
	// UnicodeError: invalid byte sequence or unsupported error handler (e.g., idna rejecting replace).
	unicodeFailure
	// Non-UnicodeError exception (ISO-2022-JP-2 ESC N Roman internal error, punycode OverflowError, or Windows OSError).
	internalFailure
)

// decoded stores the replace-mode text (lone surrogates mapped to U+FFFD) plus strict and replace error flags.
type decoded struct {
	text    string
	strict  failure
	replace failure
}

// codec represents a resolved CPython encoding.
type codec struct {
	kind codecKind
	// decode decodes raw bytes; set when kind == decodedCodec.
	decode func(raw []byte) decoded
}

// checks reports whether CPython accepts the coding cookie lines (no NUL bytes and no strict UnicodeError).
func (c codec) checks(line []byte) bool {
	if bytes.IndexByte(line, 0) >= 0 {
		return false
	}
	switch c.kind {
	case unicodeCodec:
		_, bad := decodeUTF8(line)
		return bad < 0
	case refusedCodec:
		return false
	}
	return c.decode(line).strict != unicodeFailure
}

// view returns the decoded text and whether it matches the UTF-8 view; codecs raising UnicodeError under replace fall back to Latin-1.
func (c codec) view(raw []byte, text string) (string, bool) {
	d := c.decode(raw)
	if d.replace == unicodeFailure {
		return latin1(raw), false
	}
	return d.text, d.replace == noFailure && d.text == text
}

// latin1 decodes raw bytes directly as Latin-1 code points.
func latin1(raw []byte) string {
	var out strings.Builder
	out.Grow(len(raw))
	for _, b := range raw {
		out.WriteRune(rune(b))
	}
	return out.String()
}

// lookupCodec resolves an encoding name using CPython normalization, Lib/encodings/aliases.py,
// module tables, and Windows code page fallback.
func lookupCodec(name string) (codec, bool) {
	var folded []byte
	punct := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' {
			if punct && len(folded) > 0 {
				folded = append(folded, '_')
			}
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			folded = append(folded, c)
			punct = false
		} else {
			punct = true
		}
	}
	key := string(folded)
	modules := []string{key}
	aliases := codecAliases()
	if alias, ok := aliases[key]; ok {
		modules = []string{alias, key}
	} else if alias, ok := aliases[strings.ReplaceAll(key, ".", "_")]; ok {
		modules = []string{alias, key}
	}
	for _, module := range modules {
		if module == "" || strings.Contains(module, ".") {
			continue
		}
		if c, ok := codecModules()[module]; ok {
			return c, true
		}
		if c, ok := codePageModule(module); ok {
			return c, true
		}
	}
	// CPython passes normalized lowercase names to search functions (so cp65--000 becomes cp65_000).
	return codePageNamed(key)
}

// aliasList maps CPython Lib/encodings/aliases.py aliases to module names. csHPRoman8 is intentionally mixed-case and unreachable via lowercase lookup.
const aliasList = `ascii: 646 ansi_x3.4_1968 ansi_x3_4_1968 ansi_x3.4_1986 cp367 csascii ibm367 iso646_us iso_646.irv_1991 iso_ir_6 us us_ascii
base64_codec: base64 base_64
big5: big5_tw csbig5 x_mac_trad_chinese
big5hkscs: big5_hkscs hkscs
bz2_codec: bz2
cp037: 037 csibm037 ebcdic_cp_ca ebcdic_cp_nl ebcdic_cp_us ebcdic_cp_wt ibm037 ibm039
cp1026: 1026 csibm1026 ibm1026
cp1125: 1125 ibm1125 cp866u ruscii
cp1140: 1140 cp01140 csibm01140 ebcdic_us_37_euro ibm01140 ibm1140
cp1250: 1250 windows_1250
cp1251: 1251 windows_1251
cp1252: 1252 windows_1252
cp1253: 1253 windows_1253
cp1254: 1254 windows_1254
cp1255: 1255 windows_1255
cp1256: 1256 windows_1256
cp1257: 1257 windows_1257
cp1258: 1258 windows_1258
cp273: 273 ibm273 csibm273
cp424: 424 csibm424 ebcdic_cp_he ibm424
cp437: 437 cspc8codepage437 ibm437
cp500: 500 csibm500 ebcdic_cp_be ebcdic_cp_ch ibm500
cp775: 775 cspc775baltic ibm775
cp850: 850 cspc850multilingual ibm850
cp852: 852 cspcp852 ibm852
cp855: 855 csibm855 ibm855
cp857: 857 csibm857 ibm857
cp858: 858 cp00858 csibm00858 csibm858 ibm00858 ibm858 pc_multilingual_850_euro
cp860: 860 csibm860 ibm860
cp861: 861 cp_is csibm861 ibm861
cp862: 862 cspc862latinhebrew ibm862
cp863: 863 csibm863 ibm863
cp864: 864 csibm864 ibm864
cp865: 865 csibm865 ibm865
cp866: 866 csibm866 ibm866
cp869: 869 cp_gr csibm869 ibm869
cp874: 874 ms874 windows_874
cp932: 932 ms932 mskanji ms_kanji windows_31j
cp949: 949 ms949 uhc
cp950: 950 ms950
euc_jis_2004: jisx0213 eucjis2004 euc_jis2004
euc_jisx0213: eucjisx0213
euc_jp: eucjp ujis u_jis
euc_kr: euckr korean ksc5601 ks_c_5601 ks_c_5601_1987 ksx1001 ks_x_1001 cseuckr x_mac_korean
gb18030: gb18030_2000
gb2312: chinese csiso58gb231280 euc_cn euccn eucgb2312_cn gb2312_1980 gb2312_80 iso_ir_58 x_mac_simp_chinese
gbk: 936 cp936 ms936
hex_codec: hex
hp_roman8: roman8 r8 csHPRoman8 cp1051 ibm1051
hz: hzgb hz_gb hz_gb_2312
iso2022_jp_1: iso2022jp_1 iso_2022_jp_1
iso2022_jp_2004: iso_2022_jp_2004 iso2022jp_2004
iso2022_jp_2: iso2022jp_2 iso_2022_jp_2
iso2022_jp_3: iso2022jp_3 iso_2022_jp_3
iso2022_jp: csiso2022jp iso2022jp iso_2022_jp
iso2022_jp_ext: iso2022jp_ext iso_2022_jp_ext
iso2022_kr: csiso2022kr iso2022kr iso_2022_kr
iso8859_10: csisolatin6 iso_8859_10 iso_8859_10_1992 iso_ir_157 l6 latin6
iso8859_11: thai iso_8859_11 iso_8859_11_2001
iso8859_13: iso_8859_13 l7 latin7
iso8859_14: iso_8859_14 iso_8859_14_1998 iso_celtic iso_ir_199 l8 latin8
iso8859_15: iso_8859_15 l9 latin9
iso8859_16: iso_8859_16 iso_8859_16_2001 iso_ir_226 l10 latin10
iso8859_2: csisolatin2 iso_8859_2 iso_8859_2_1987 iso_ir_101 l2 latin2
iso8859_3: csisolatin3 iso_8859_3 iso_8859_3_1988 iso_ir_109 l3 latin3
iso8859_4: csisolatin4 iso_8859_4 iso_8859_4_1988 iso_ir_110 l4 latin4
iso8859_5: csisolatincyrillic cyrillic iso_8859_5 iso_8859_5_1988 iso_ir_144
iso8859_6: arabic asmo_708 csisolatinarabic ecma_114 iso_8859_6 iso_8859_6_1987 iso_ir_127
iso8859_7: csisolatingreek ecma_118 elot_928 greek greek8 iso_8859_7 iso_8859_7_1987 iso_ir_126
iso8859_8: csisolatinhebrew hebrew iso_8859_8 iso_8859_8_1988 iso_ir_138 iso_8859_8_i iso_8859_8_e
iso8859_9: csisolatin5 iso_8859_9 iso_8859_9_1989 iso_ir_148 l5 latin5
johab: cp1361 ms1361
koi8_r: cskoi8r
kz1048: kz_1048 rk1048 strk1048_2002
latin_1: 8859 cp819 csisolatin1 ibm819 iso8859 iso8859_1 iso_8859_1 iso_8859_1_1987 iso_ir_100 l1 latin latin1
mac_cyrillic: maccyrillic
mac_greek: macgreek
mac_iceland: maciceland
mac_latin2: maccentraleurope mac_centeuro maclatin2
mac_roman: macintosh macroman
mac_turkish: macturkish
mbcs: ansi dbcs
ptcp154: csptcp154 pt154 cp154 cyrillic_asian
quopri_codec: quopri quoted_printable quotedprintable
rot_13: rot13
shift_jis_2004: shiftjis2004 sjis_2004 s_jis_2004
shift_jis: csshiftjis shiftjis sjis s_jis x_mac_japanese
shift_jisx0213: shiftjisx0213 sjisx0213 s_jisx0213
tis_620: tis620 tis_620_0 tis_620_2529_0 tis_620_2529_1 iso_ir_166
utf_16_be: unicodebigunmarked utf_16be
utf_16_le: unicodelittleunmarked utf_16le
utf_16: u16 utf16
utf_32_be: utf_32be
utf_32_le: utf_32le
utf_32: u32 utf32
utf_7: u7 utf7 unicode_1_1_utf_7
utf_8: u8 utf utf8 utf8_ucs2 utf8_ucs4 cp65001
uu_codec: uu
zlib_codec: zip zlib`

// codecAliases builds the alias-to-module lookup map.
var codecAliases = sync.OnceValue(func() map[string]string {
	aliases := map[string]string{}
	for _, line := range strings.Split(aliasList, "\n") {
		module, names, _ := strings.Cut(line, ":")
		for _, name := range strings.Fields(names) {
			aliases[name] = module
		}
	}
	return aliases
})

// singleByteModules lists single-byte Lib/encodings modules with tables stored in charsets.bin.
const singleByteModules = `cp037 cp1006 cp1026 cp1125 cp1140 cp1250 cp1251 cp1252 cp1253 cp1254 cp1255 cp1256 cp1257 cp1258 cp273 cp424
cp437 cp500 cp720 cp737 cp775 cp850 cp852 cp855 cp856 cp857 cp858 cp860 cp861 cp862 cp863 cp864 cp865 cp866 cp869 cp874 cp875
hp_roman8 iso8859_10 iso8859_11 iso8859_13 iso8859_14 iso8859_15 iso8859_16 iso8859_2 iso8859_3 iso8859_4 iso8859_5 iso8859_6
iso8859_7 iso8859_8 iso8859_9 koi8_r koi8_t koi8_u kz1048 mac_arabic mac_croatian mac_cyrillic mac_farsi mac_greek mac_iceland
mac_latin2 mac_roman mac_romanian mac_turkish palmos ptcp154 tis_620`

// codecModules maps CPython encoding module names to codecs (excluding Windows-only mbcs and oem).
var codecModules = sync.OnceValue(func() map[string]codec {
	refused := codec{kind: refusedCodec}
	latin := codec{kind: decodedCodec, decode: func(raw []byte) decoded { return decoded{text: latin1(raw)} }}
	modules := map[string]codec{
		"utf_8": {kind: unicodeCodec}, "utf_8_sig": {kind: unicodeCodec},
		"base64_codec": refused, "bz2_codec": refused, "hex_codec": refused, "quopri_codec": refused, "rot_13": refused, "uu_codec": refused,
		"zlib_codec": refused, "undefined": refused,

		"ascii":   {kind: decodedCodec, decode: decodeASCII},
		"latin_1": latin, "iso8859_1": latin, "charmap": latin,

		"big5": multibyteCodec(nil, (*charsetTables).big5Decoder), "cp950": multibyteCodec(nil, (*charsetTables).cp950),
		"big5hkscs": multibyteCodec(nil, (*charsetTables).big5HKSCS),
		"shift_jis": multibyteCodec(nil, (*charsetTables).shiftJIS), "cp932": multibyteCodec(nil, (*charsetTables).cp932),
		"euc_jp": multibyteCodec(nil, (*charsetTables).eucJP), "euc_jis_2004": multibyteCodec(nil, eucJIS2004(2004)),
		"euc_jisx0213": multibyteCodec(nil, eucJIS2004(2000)), "shift_jis_2004": multibyteCodec(nil, shiftJIS2004(2004)),
		"shift_jisx0213": multibyteCodec(nil, shiftJIS2004(2000)),
		"euc_kr":         multibyteCodec(nil, (*charsetTables).eucKR), "cp949": multibyteCodec(nil, (*charsetTables).cp949),
		"johab":  multibyteCodec(nil, (*charsetTables).johab),
		"gb2312": multibyteCodec(nil, (*charsetTables).gb2312Decoder), "gbk": multibyteCodec(nil, (*charsetTables).gbk),
		"gb18030": multibyteCodec(nil, (*charsetTables).gb18030), "hz": multibyteCodec(nil, (*charsetTables).hz),

		"utf_16": plain(utf16Codec(false, true)), "utf_16_le": plain(utf16Codec(false, false)),
		"utf_16_be": plain(utf16Codec(true, false)), "utf_32": plain(utf32Codec(false, true)),
		"utf_32_le": plain(utf32Codec(false, false)), "utf_32_be": plain(utf32Codec(true, false)),
		"utf_7":              plain(decodeUTF7),
		"unicode_escape":     plain(func(raw []byte) (string, bool) { return decodeEscapes(raw, false) }),
		"raw_unicode_escape": plain(func(raw []byte) (string, bool) { return decodeEscapes(raw, true) }),
		"punycode":           {kind: decodedCodec, decode: func(raw []byte) decoded { return decodePunycode(raw, 0) }},
		"idna":               {kind: decodedCodec, decode: decodeIDNA},
	}
	for _, module := range strings.Fields(singleByteModules) {
		modules[module] = codec{kind: decodedCodec, decode: singleByte(module)}
	}
	for module, config := range isoConfigs() {
		modules[module] = multibyteCodec(isoInit, config.decoder())
	}
	return modules
})

// multibyteCodec wraps a stateful or stateless CJK decoder.
func multibyteCodec(init func(*mbState), dec mbDecoder) codec {
	return codec{kind: decodedCodec, decode: multibyte(init, dec)}
}

// plain wraps a decoder returning (text, clean) without non-UnicodeError failures.
func plain(decode func([]byte) (string, bool)) codec {
	return codec{kind: decodedCodec, decode: func(raw []byte) decoded {
		text, clean := decode(raw)
		d := decoded{text: text}
		if !clean {
			d.strict = unicodeFailure
		}
		return d
	}}
}

// decodeASCII decodes ASCII bytes, replacing bytes >= 0x80 with U+FFFD.
func decodeASCII(raw []byte) decoded {
	var out strings.Builder
	out.Grow(len(raw))
	d := decoded{}
	for _, b := range raw {
		if b >= utf8.RuneSelf {
			out.WriteRune(utf8.RuneError)
			d.strict = unicodeFailure
			continue
		}
		out.WriteByte(b)
	}
	d.text = out.String()
	return d
}

// utf16Codec decodes UTF-16 with optional BOM detection, replacing invalid surrogates or trailing bytes with U+FFFD.
func utf16Codec(bigEndian, bom bool) func([]byte) (string, bool) {
	return func(raw []byte) (string, bool) {
		be := bigEndian
		if bom && len(raw) >= 2 {
			switch {
			case raw[0] == 0xff && raw[1] == 0xfe:
				raw, be = raw[2:], false
			case raw[0] == 0xfe && raw[1] == 0xff:
				raw, be = raw[2:], true
			}
		}
		unit := func(i int) rune {
			if be {
				return rune(raw[i])<<8 | rune(raw[i+1])
			}
			return rune(raw[i+1])<<8 | rune(raw[i])
		}
		var out strings.Builder
		clean := true
		i := 0
		for i+1 < len(raw) {
			switch u := unit(i); {
			case u < 0xd800 || u > 0xdfff:
				out.WriteRune(u)
				i += 2
			case u >= 0xdc00:
				out.WriteRune(utf8.RuneError)
				clean, i = false, i+2
			case len(raw)-i < 4:
				out.WriteRune(utf8.RuneError)
				clean, i = false, len(raw)
			default:
				if v := unit(i + 2); v >= 0xdc00 && v <= 0xdfff {
					out.WriteRune(0x10000 + (u-0xd800)<<10 + (v - 0xdc00))
					i += 4
				} else {
					out.WriteRune(utf8.RuneError)
					clean, i = false, i+2
				}
			}
		}
		if i < len(raw) {
			out.WriteRune(utf8.RuneError)
			clean = false
		}
		return out.String(), clean
	}
}

// utf32Codec decodes UTF-32 with optional BOM detection, replacing out-of-range or surrogate values and trailing bytes with U+FFFD.
func utf32Codec(bigEndian, bom bool) func([]byte) (string, bool) {
	return func(raw []byte) (string, bool) {
		be := bigEndian
		if bom && len(raw) >= 4 {
			switch {
			case raw[0] == 0xff && raw[1] == 0xfe && raw[2] == 0 && raw[3] == 0:
				raw, be = raw[4:], false
			case raw[0] == 0 && raw[1] == 0 && raw[2] == 0xfe && raw[3] == 0xff:
				raw, be = raw[4:], true
			}
		}
		var out strings.Builder
		clean := true
		i := 0
		for ; i+3 < len(raw); i += 4 {
			u := uint32(raw[i]) | uint32(raw[i+1])<<8 | uint32(raw[i+2])<<16 | uint32(raw[i+3])<<24
			if be {
				u = uint32(raw[i+3]) | uint32(raw[i+2])<<8 | uint32(raw[i+1])<<16 | uint32(raw[i])<<24
			}
			if u > unicode.MaxRune || u >= 0xd800 && u <= 0xdfff {
				out.WriteRune(utf8.RuneError)
				clean = false
				continue
			}
			out.WriteRune(rune(u))
		}
		if i < len(raw) {
			out.WriteRune(utf8.RuneError)
			clean = false
		}
		return out.String(), clean
	}
}

// base64Value returns the 0-63 base64 value for a UTF-7 character, or -1.
func base64Value(c byte) int {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26
	case c >= '0' && c <= '9':
		return int(c-'0') + 52
	case c == '+':
		return 62
	case c == '/':
		return 63
	}
	return -1
}

// decodeUTF7 decodes UTF-7 following CPython semantics (+ shifts into base64 UTF-16, +- produces '+', invalid sequences emit U+FFFD).
func decodeUTF7(raw []byte) (string, bool) {
	var out strings.Builder
	clean := true
	bad := func() {
		out.WriteRune(utf8.RuneError)
		clean = false
	}
	shifted := false
	var buffer uint64
	var surrogate rune
	bits := 0
	for s := 0; s < len(raw); {
		ch := raw[s]
		if shifted {
			if v := base64Value(ch); v >= 0 {
				buffer = buffer<<6 | uint64(v)
				bits += 6
				s++
				if bits >= 16 {
					unit := rune(buffer >> (bits - 16) & 0xffff)
					bits -= 16
					buffer &= 1<<bits - 1
					if surrogate != 0 {
						if unit >= 0xdc00 && unit <= 0xdfff {
							out.WriteRune(0x10000 + (surrogate-0xd800)<<10 + (unit - 0xdc00))
							surrogate = 0
							continue
						}
						out.WriteRune(utf8.RuneError)
						surrogate = 0
					}
					switch {
					case unit >= 0xd800 && unit <= 0xdbff:
						surrogate = unit
					case unit >= 0xdc00 && unit <= 0xdfff:
						out.WriteRune(utf8.RuneError)
					default:
						out.WriteRune(unit)
					}
				}
				continue
			}
			shifted = false
			if bits >= 6 || bits > 0 && buffer != 0 {
				// Incomplete character or non-zero trailing bits consume the closing byte.
				s++
				surrogate = 0
				bad()
				continue
			}
			if surrogate != 0 && ch <= 127 {
				out.WriteRune(utf8.RuneError)
			}
			surrogate = 0
			if ch == '-' {
				s++
			}
			continue
		}
		switch {
		case ch == '+':
			s++
			switch {
			case s < len(raw) && raw[s] == '-':
				s++
				out.WriteByte('+')
			case s < len(raw) && base64Value(raw[s]) < 0:
				s++
				bad()
			default:
				shifted, surrogate, bits, buffer = true, 0, 0, 0
			}
		case ch <= 127:
			s++
			out.WriteByte(ch)
		default:
			s++
			bad()
		}
	}
	if shifted && (surrogate != 0 || bits >= 6 || bits > 0 && buffer != 0) {
		bad()
	}
	return out.String(), clean
}

// hexValue returns the 0-15 value for a hex digit, or -1.
func hexValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// decodeEscapes decodes unicode_escape (or raw_unicode_escape when raw is true) over Latin-1 bytes.
func decodeEscapes(src []byte, raw bool) (string, bool) {
	var out strings.Builder
	clean := true
	bad := func() {
		out.WriteRune(utf8.RuneError)
		clean = false
	}
	for s := 0; s < len(src); {
		c := src[s]
		s++
		if c != '\\' {
			out.WriteRune(rune(c))
			continue
		}
		if s >= len(src) {
			if raw {
				out.WriteByte('\\')
			} else {
				bad()
			}
			continue
		}
		c = src[s]
		s++
		if raw && c != 'u' && c != 'U' {
			out.WriteByte('\\')
			out.WriteRune(rune(c))
			continue
		}
		switch c {
		case '\n':
		case '\\', '\'', '"':
			out.WriteByte(c)
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 't':
			out.WriteByte('\t')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 'v':
			out.WriteByte('\v')
		case 'a':
			out.WriteByte('\a')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			ch := rune(c - '0')
			for k := 0; k < 2 && s < len(src) && src[s] >= '0' && src[s] <= '7'; k++ {
				ch = ch<<3 + rune(src[s]-'0')
				s++
			}
			out.WriteRune(ch)
		case 'x', 'u', 'U':
			count := 8
			switch c {
			case 'x':
				count = 2
			case 'u':
				count = 4
			}
			ch, ok := rune(0), true
			for ; count > 0; count-- {
				if s >= len(src) || hexValue(src[s]) < 0 {
					ok = false
					break
				}
				ch = ch<<4 | rune(hexValue(src[s]))
				s++
			}
			if !ok || ch > unicode.MaxRune || ch < 0 {
				bad()
				continue
			}
			out.WriteRune(ch)
		case 'N':
			if s >= len(src) || src[s] != '{' {
				bad()
				continue
			}
			s++
			start := s
			for s < len(src) && src[s] != '}' {
				s++
			}
			if s >= len(src) {
				bad()
				continue
			}
			if s > start {
				name := src[start:s]
				s++
				if r, ok := charNamed(name); ok {
					out.WriteRune(r)
					continue
				}
			}
			bad()
		default:
			out.WriteByte('\\')
			out.WriteRune(rune(c))
		}
	}
	return out.String(), clean
}

// Hangul syllable component names for \N{HANGUL SYLLABLE ...} lookups.
var (
	hangulLead  = []string{"G", "GG", "N", "D", "DD", "R", "M", "B", "BB", "S", "SS", "", "J", "JJ", "C", "K", "T", "P", "H"}
	hangulVowel = []string{"A", "AE", "YA", "YAE", "EO", "E", "YEO", "YE", "O", "WA", "WAE", "OE", "YO", "U", "WEO", "WE", "WI", "YU", "EU",
		"YI", "I"}
	hangulTrail = []string{"", "G", "GG", "GS", "N", "NJ", "NH", "D", "L", "LG", "LM", "LB", "LS", "LT", "LP", "LH", "M", "B", "BS", "S", "SS",
		"NG", "J", "C", "K", "T", "P", "H"}
)

// charNamed resolves a \N{...} character name following CPython's unicodedata _getcode rules.
func charNamed(name []byte) (rune, bool) {
	upper := make([]byte, len(name))
	for i, c := range name {
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		upper[i] = c
	}
	if rest, ok := bytes.CutPrefix(upper, []byte("HANGUL SYLLABLE ")); ok {
		lead, n := syllable(rest, hangulLead)
		rest = rest[n:]
		vowel, n := syllable(rest, hangulVowel)
		rest = rest[n:]
		trail, n := syllable(rest, hangulTrail)
		if lead < 0 || vowel < 0 || trail < 0 || n != len(rest) {
			return 0, false
		}
		return rune(0xac00 + (lead*21+vowel)*28 + trail), true
	}
	t := charsets()
	for _, derived := range []struct {
		prefix string
		spans  []span
	}{{"CJK UNIFIED IDEOGRAPH-", t.cjk}, {"TANGUT IDEOGRAPH-", t.tangut}} {
		code, ok := bytes.CutPrefix(upper, []byte(derived.prefix))
		if !ok {
			continue
		}
		if len(code) < 4 || len(code) > 6 || code[0] == '0' {
			return 0, false
		}
		v := rune(0)
		for _, c := range code {
			h := hexValue(c)
			if h < 0 {
				return 0, false
			}
			v = v<<4 | rune(h)
		}
		for _, s := range derived.spans {
			if v >= s.a && v <= s.b {
				return v, true
			}
		}
		return 0, false
	}
	r, ok := charNames()[string(upper)]
	return r, ok
}

// syllable returns the index and byte length of the longest matching syllable component at the start of text, or (-1, 0).
func syllable(text []byte, names []string) (int, int) {
	best, length := -1, -1
	for i, name := range names {
		if len(name) <= length {
			continue
		}
		if bytes.HasPrefix(text, []byte(name)) {
			best, length = i, len(name)
		}
	}
	return best, max(length, 0)
}

// punyThreshold computes the RFC 3492 threshold for digit j and bias.
func punyThreshold(j, bias int) int {
	return max(1, min(26, 36*(j+1)-bias))
}

// punyAdapt computes the next RFC 3492 bias after delta over chars code points.
func punyAdapt(delta *big.Int, first bool, chars int) int {
	d := new(big.Int).Set(delta)
	if first {
		d.Quo(d, big.NewInt(700))
	} else {
		d.Quo(d, big.NewInt(2))
	}
	d.Add(d, new(big.Int).Quo(d, big.NewInt(int64(chars))))
	divisions := 0
	limit := big.NewInt(455)
	for d.Cmp(limit) > 0 {
		d.Quo(d, big.NewInt(35))
		divisions += 36
	}
	small := d.Int64()
	return divisions + int(36*small/(small+38))
}

// maxSsize is the maximum signed 64-bit Py_ssize_t value.
const maxSsize = 1<<63 - 1

// decodePunycode decodes punycode following CPython's Lib/encodings/punycode.py;
// outer offsets the error position for caller prefixes (e.g., xn--).
func decodePunycode(text []byte, outer int64) decoded {
	d := decoded{}
	fail := func(f failure) {
		if d.strict == noFailure {
			d.strict = f
		}
	}
	var base []rune
	extended := text
	// Maximum error offset before exceeding Py_ssize_t.
	limit := new(big.Int).Sub(big.NewInt(maxSsize), big.NewInt(outer))
	if at := bytes.LastIndexByte(text, '-'); at >= 0 {
		limit.Sub(limit, big.NewInt(int64(at+1)))
		for _, b := range text[:at] {
			if b >= utf8.RuneSelf {
				base = append(base, utf8.RuneError)
				fail(unicodeFailure)
				continue
			}
			base = append(base, rune(b))
		}
		extended = text[at+1:]
	}
	char := big.NewInt(0x80)
	pos := big.NewInt(-1)
	bias := 72
	maxRune := big.NewInt(unicode.MaxRune)
	for at := 0; at < len(extended); {
		start := at
		result, w := big.NewInt(0), big.NewInt(1)
		for j := 0; ; j++ {
			if at >= len(extended) {
				fail(unicodeFailure)
				d.text = string(base)
				return d
			}
			c := extended[at]
			at++
			digit := 0
			switch {
			case c >= 'A' && c <= 'Z':
				digit = int(c - 'A')
			case c >= 'a' && c <= 'z':
				digit = int(c - 'a')
			case c >= '0' && c <= '9':
				digit = int(c) - 22
			default:
				fail(unicodeFailure)
				d.text = string(base)
				return d
			}
			t := punyThreshold(j, bias)
			result.Add(result, new(big.Int).Mul(big.NewInt(int64(digit)), w))
			if digit < t {
				break
			}
			w.Mul(w, big.NewInt(int64(36-t)))
		}
		pos.Add(pos, new(big.Int).Add(result, big.NewInt(1)))
		size := big.NewInt(int64(len(base) + 1))
		char.Add(char, new(big.Int).Quo(pos, size))
		if char.Cmp(maxRune) > 0 {
			if pos.Cmp(limit) > 0 {
				fail(internalFailure)
			}
			fail(unicodeFailure)
			char.SetInt64('?')
		}
		pos.Mod(pos, size)
		p := int(pos.Int64())
		base = append(base[:p], append([]rune{rune(char.Int64())}, base[p:]...)...)
		bias = punyAdapt(result, start == 0, len(base))
	}
	d.text = string(base)
	return d
}

// encodePunycode encodes a label into RFC 3492 punycode.
func encodePunycode(label string) string {
	runes := []rune(label)
	var out []byte
	for _, r := range runes {
		if r < utf8.RuneSelf {
			out = append(out, byte(r))
		}
	}
	basic := len(out)
	if basic > 0 {
		out = append(out, '-')
	}
	const digits = "abcdefghijklmnopqrstuvwxyz0123456789"
	n, delta, bias, handled := rune(0x80), 0, 72, basic
	for handled < len(runes) {
		next := rune(unicode.MaxRune + 1)
		for _, r := range runes {
			if r >= n && r < next {
				next = r
			}
		}
		delta += int(next-n) * (handled + 1)
		n = next
		for _, r := range runes {
			if r < n {
				delta++
			}
			if r != n {
				continue
			}
			q := delta
			for j := 0; ; j++ {
				t := punyThreshold(j, bias)
				if q < t {
					break
				}
				out = append(out, digits[t+(q-t)%(36-t)])
				q = (q - t) / (36 - t)
			}
			out = append(out, digits[q])
			bias = punyAdapt(big.NewInt(int64(delta)), handled == basic, handled+1)
			delta = 0
			handled++
		}
		delta++
		n++
	}
	return string(out)
}

// decodeIDNA decodes IDNA labels. Replace mode always fails with UnicodeError so callers fall back to Latin-1.
func decodeIDNA(raw []byte) decoded {
	return decoded{strict: idnaStrict(raw), replace: unicodeFailure}
}

// idnaStrict validates IDNA 2003 labels strictly following CPython's idna codec.
func idnaStrict(line []byte) failure {
	if len(line) == 0 || !bytes.Contains(bytes.ToLower(line), []byte("xn--")) && ascii(string(line)) {
		return noFailure
	}
	labels := bytes.Split(line, []byte("."))
	if len(labels[len(labels)-1]) == 0 {
		labels = labels[:len(labels)-1]
	}
	// Label offset in input, added to punycode OverflowError position checks.
	offset := -1
	for _, label := range labels {
		offset++
		start := int64(offset)
		offset += len(label)
		if len(label) > 1024 {
			return unicodeFailure
		}
		lower := bytes.ToLower(label)
		if !bytes.HasPrefix(lower, []byte("xn--")) {
			if !ascii(string(label)) {
				return unicodeFailure
			}
			continue
		}
		result := decodePunycode(label[4:], start+4)
		if result.strict != noFailure {
			return result.strict
		}
		back, ok := idnaASCII(result.text)
		if !ok || back != string(lower) {
			return unicodeFailure
		}
	}
	return noFailure
}

// idnaASCII runs IDNA 2003 ToASCII on a label, returning (encoded, true) or ("", false) on error.
func idnaASCII(label string) (string, bool) {
	if ascii(label) {
		return label, len(label) > 0 && len(label) < 64
	}
	prepped, ok := nameprep(label)
	if !ok {
		return "", false
	}
	if ascii(prepped) {
		return prepped, len(prepped) > 0 && len(prepped) < 64
	}
	if strings.HasPrefix(strings.ToLower(prepped), "xn--") {
		return "", false
	}
	encoded := "xn--" + encodePunycode(prepped)
	return encoded, len(encoded) < 64
}

// nameprep applies RFC 3454 Stringprep and Unicode 3.2 NFKC following CPython's Lib/encodings/idna.py.
func nameprep(label string) (string, bool) {
	t := charsets()
	var mapped []rune
	for _, r := range label {
		if inSpans(t.nameprepB1, r) {
			continue
		}
		if to, ok := t.nameprepB2[r]; ok {
			mapped = append(mapped, to...)
			continue
		}
		mapped = append(mapped, r)
	}
	runes := nfkc32(mapped)
	rightToLeft := false
	for _, r := range runes {
		if inSpans(t.nameprepProhibited, r) {
			return "", false
		}
		rightToLeft = rightToLeft || inSpans(t.nameprepRandAL, r)
	}
	if rightToLeft {
		for _, r := range runes {
			if inSpans(t.nameprepL, r) {
				return "", false
			}
		}
		if !inSpans(t.nameprepRandAL, runes[0]) || !inSpans(t.nameprepRandAL, runes[len(runes)-1]) {
			return "", false
		}
	}
	return string(runes), true
}

// nfkc32 applies Unicode 3.2 compatibility decomposition and CPython composition rules.
func nfkc32(runes []rune) []rune {
	t := charsets()
	var dec []rune
	for _, r := range runes {
		if r >= 0xac00 && r <= 0xd7a3 {
			s := r - 0xac00
			dec = append(dec, 0x1100+s/588, 0x1161+s%588/28)
			if s%28 != 0 {
				dec = append(dec, 0x11a7+s%28)
			}
		} else if to, ok := t.nfkd32[r]; ok {
			dec = append(dec, to...)
		} else {
			dec = append(dec, r)
		}
	}
	for i := 0; i < len(dec); {
		if t.ccc[dec[i]] == 0 {
			i++
			continue
		}
		start := i
		for i < len(dec) && t.ccc[dec[i]] != 0 {
			i++
		}
		run := dec[start:i]
		sort.SliceStable(run, func(a, b int) bool { return t.ccc[run[a]] < t.ccc[run[b]] })
	}
	out := make([]rune, 0, len(dec))
	skipped := make([]bool, len(dec))
	for i := 0; i < len(dec); {
		if skipped[i] {
			i++
			continue
		}
		code := dec[i]
		if code >= 0x1100 && code < 0x1113 && i+1 < len(dec) && dec[i+1] >= 0x1161 && dec[i+1] < 0x1176 {
			s := 0xac00 + ((code-0x1100)*21+dec[i+1]-0x1161)*28
			i += 2
			if i < len(dec) && dec[i] > 0x11a7 && dec[i] < 0x11c3 {
				s += dec[i] - 0x11a7
				i++
			}
			out = append(out, s)
			continue
		}
		if !t.composeFirst[code] {
			out = append(out, code)
			i++
			continue
		}
		comb := byte(0)
		for i1 := i + 1; i1 < len(dec); {
			comb1 := t.ccc[dec[i1]]
			if comb != 0 {
				if comb1 == 0 {
					break
				}
				if comb >= comb1 {
					i1++
					continue
				}
			}
			composite, ok := t.compose[[2]rune{code, dec[i1]}]
			if !ok {
				if comb1 == 0 {
					break
				}
				comb = comb1
				i1++
				continue
			}
			code = composite
			skipped[i1] = true
			i1++
			if !t.composeFirst[code] {
				break
			}
		}
		out = append(out, code)
		i++
	}
	return out
}
