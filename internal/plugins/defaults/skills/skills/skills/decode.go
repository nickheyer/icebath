package skills

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/skills"
)

// Byte order mark of UTF-8, which a file may open with
var utf8BOM = []byte("\xef\xbb\xbf")

// The texts a file's bytes run as, and findings for the tricks seen: the UTF-8 view, with what is not UTF-8 replaced; the view a .py
// file's coding line declares, which CPython runs; and the view without NUL bytes, which bash runs. A scan must read what the
// interpreter runs: a coding line such as utf-7 decodes a file that is clean ASCII into another program, and bash drops NUL bytes,
// so c\0url ... | ba\0sh runs while it beats every rule
func decodedViews(raw []byte, rel, suffix string) ([]string, []skills.Finding) {
	body := bytes.TrimPrefix(raw, utf8BOM)
	text, bad := decodeUTF8(body)
	texts := []string{text}
	var findings []skills.Finding
	if bad >= 0 {
		// Bytes that are not UTF-8 raise suspicion rather than leave the file unscanned: every rule still reads it
		findings = append(findings, skills.Finding{PatternID: "invalid_utf8", Severity: "high", Category: "injection", File: rel,
			Line: lineAt(body[:bad]), Match: "non-UTF-8 bytes",
			Description: "invalid UTF-8 decoded with replacement (possible encoding-obfuscated payload)"})
	}
	if suffix == ".py" {
		// Upstream decodes the original bytes with the codec and replace and adds that text when it differs: every codec here
		// decodes as CPython 3.14 does, and idna, which raises under replace, gives upstream's Latin-1 view, always added
		if name, c, ok := declaredCodec(raw); ok && c.kind != unicodeCodec {
			alt, same := c.view(raw, texts[0])
			if !same {
				texts = append(texts, alt)
				findings = append(findings, skills.Finding{PatternID: "non_utf8_source_encoding", Severity: "high", Category: "obfuscation",
					File: rel, Line: 1, Match: "coding: " + name,
					Description: "Python source declares the " + name + " encoding (possible encoding-obfuscated payload)"})
			}
		}
	}
	if at := strings.IndexByte(texts[0], 0); at >= 0 {
		texts = append(texts, strings.ReplaceAll(texts[0], "\x00", ""))
		findings = append(findings, skills.Finding{PatternID: "nul_byte", Severity: "high", Category: "obfuscation", File: rel,
			Line: lineAt([]byte(texts[0][:at])), Match: "NUL byte", Description: "NUL byte in a text file (possible pattern-splitting obfuscation)"})
	}
	return texts, findings
}

// Line, from 1, that what follows the text sits on, breaking lines on CRLF, LF and a lone CR as the scan does
func lineAt(prefix []byte) int {
	line := 1
	for i := 0; i < len(prefix); i++ {
		switch prefix[i] {
		case '\n':
			line++
		case '\r':
			if i+1 == len(prefix) || prefix[i+1] != '\n' {
				line++
			}
		}
	}
	return line
}

// Text of UTF-8 bytes with each maximal invalid subpart replaced by one U+FFFD, as Python's decoder replaces, and the offset of the
// first invalid byte, -1 when every byte is UTF-8
func decodeUTF8(b []byte) (string, int) {
	var out strings.Builder
	out.Grow(len(b))
	bad := -1
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			out.WriteByte(c)
			i++
			continue
		}
		need, lo, hi := 0, byte(0x80), byte(0xbf)
		switch {
		case c >= 0xc2 && c <= 0xdf:
			need = 1
		case c == 0xe0:
			need, lo = 2, 0xa0
		case c >= 0xe1 && c <= 0xec, c == 0xee, c == 0xef:
			need = 2
		case c == 0xed:
			need, hi = 2, 0x9f
		case c == 0xf0:
			need, lo = 3, 0x90
		case c >= 0xf1 && c <= 0xf3:
			need = 3
		case c == 0xf4:
			need, hi = 3, 0x8f
		}
		valid := need > 0
		n := 1
		for k := 1; valid && k <= need; k++ {
			if i+k >= len(b) || b[i+k] < lo || b[i+k] > hi {
				valid = false
				break
			}
			lo, hi = 0x80, 0xbf
			n++
		}
		if valid {
			out.Write(b[i : i+n])
		} else {
			if bad < 0 {
				bad = i
			}
			out.WriteRune(utf8.RuneError)
		}
		i += n
	}
	return out.String(), bad
}

// A PEP 263 coding line, and a line that lets the coding line come second: blank or a comment
var (
	codingCookie = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+)`)
	blankLine    = regexp.MustCompile(`^[ \t\f]*(?:[#\r\n]|$)`)
)

// Name CPython gives a declared encoding, from its first 12 characters: utf-8 and Latin-1 by their own names, others as written
func normalName(name string) string {
	enc := strings.ReplaceAll(strings.ToLower(name[:min(12, len(name))]), "_", "-")
	switch {
	case enc == "utf-8" || strings.HasPrefix(enc, "utf-8-"):
		return "utf-8"
	case enc == "latin-1" || enc == "iso-8859-1" || enc == "iso-latin-1" || strings.HasPrefix(enc, "latin-1-") ||
		strings.HasPrefix(enc, "iso-8859-1-") || strings.HasPrefix(enc, "iso-latin-1-"):
		return "iso-8859-1"
	}
	return name
}

// The encoding a Python file's coding line declares and its codec, as CPython's tokenize.detect_encoding finds it: on line 1, or on
// line 2 when line 1 is blank or a comment, a lone CR breaking lines as CPython breaks them. false when the file declares none, or
// when CPython refuses the file for it: an unknown codec, one that is not a text encoding, a byte order mark with a coding other
// than utf-8, a NUL byte or a coding line its codec cannot decode
func declaredCodec(raw []byte) (string, codec, bool) {
	lf := bytes.ReplaceAll(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")), []byte("\r"), []byte("\n"))
	first, rest := readLine(lf)
	bom := bytes.HasPrefix(first, utf8BOM)
	if bom {
		first = first[len(utf8BOM):]
	}
	if len(first) == 0 {
		return "", codec{}, false
	}
	name, c, found, refused := findCookie(first, bom)
	if refused {
		return "", codec{}, false
	}
	if found {
		return name, c, c.checks(first)
	}
	if !blankLine.Match(first) {
		return "", codec{}, false
	}
	second, _ := readLine(rest)
	if len(second) == 0 {
		return "", codec{}, false
	}
	name, c, found, refused = findCookie(second, bom)
	if refused || !found {
		return "", codec{}, false
	}
	return name, c, c.checks(append(first[:len(first):len(first)], second...))
}

// One line of the bytes with its LF, and the rest
func readLine(b []byte) ([]byte, []byte) {
	if at := bytes.IndexByte(b, '\n'); at >= 0 {
		return b[:at+1], b[at+1:]
	}
	return b, nil
}

// The encoding a coding line declares and its codec. refused when CPython refuses the file for it
func findCookie(line []byte, bom bool) (name string, c codec, found, refused bool) {
	m := codingCookie.FindSubmatch(line)
	if m == nil {
		return "", codec{}, false, false
	}
	name = normalName(string(m[1]))
	c, known := lookupCodec(name)
	if !known {
		return "", codec{}, false, true
	}
	if bom {
		if name != "utf-8" {
			return "", codec{}, false, true
		}
		name += "-sig"
	}
	return name, c, true, false
}
