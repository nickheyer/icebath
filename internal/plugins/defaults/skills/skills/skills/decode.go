package skills

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/skills"
)

// utf8BOM is the UTF-8 byte order mark prefix.
var utf8BOM = []byte("\xef\xbb\xbf")

// decodedViews returns the text views for a file along with findings for encoding tricks:
// the UTF-8 view (with replacement), any PEP 263 Python coding-line view, and a NUL-stripped view for shell scripts.
func decodedViews(raw []byte, rel, suffix string) ([]string, []skills.Finding) {
	body := bytes.TrimPrefix(raw, utf8BOM)
	text, bad := decodeUTF8(body)
	texts := []string{text}
	var findings []skills.Finding
	if bad >= 0 {
		// Flag invalid UTF-8 while keeping the file scannable.
		findings = append(findings, skills.Finding{PatternID: "invalid_utf8", Severity: "high", Category: "injection", File: rel,
			Line: lineAt(body[:bad]), Match: "non-UTF-8 bytes",
			Description: "invalid UTF-8 decoded with replacement (possible encoding-obfuscated payload)"})
	}
	if suffix == ".py" {
		// Match CPython 3.14 replace decoding; codecs raising under replace (like idna) fall back to Latin-1.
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

// lineAt returns the 1-based line number following prefix, splitting on CRLF, LF, or lone CR.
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

// decodeUTF8 decodes UTF-8 replacing maximal invalid subparts with U+FFFD (matching Python) and returns the first invalid byte offset or -1.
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

// PEP 263 coding cookie and blank/comment line patterns.
var (
	codingCookie = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+)`)
	blankLine    = regexp.MustCompile(`^[ \t\f]*(?:[#\r\n]|$)`)
)

// normalName normalizes utf-8 and latin-1 prefixes in the first 12 characters to match CPython.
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

// declaredCodec extracts a Python file's PEP 263 encoding declaration from line 1 or line 2
// (matching tokenize.detect_encoding). Returns false if absent or rejected by CPython.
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

// readLine splits b at the first LF, keeping the LF on the first slice.
func readLine(b []byte) ([]byte, []byte) {
	if at := bytes.IndexByte(b, '\n'); at >= 0 {
		return b[:at+1], b[at+1:]
	}
	return b, nil
}

// findCookie parses a PEP 263 coding cookie; refused is true if CPython rejects the declaration.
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
