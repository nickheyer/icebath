package redact

import (
	"bytes"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Marker replacing whole or partial private key blocks.
const keyMark = "[REDACTED PRIVATE KEY]"

const (
	// Expression of privateKey, which the built-in pattern list shows without compiling it.
	privateKeyExpr = `-----BEGIN[A-Z ]*PRIVATE KEY-----[\s\S]*?-----END[A-Z ]*PRIVATE KEY-----`
	// Expression of pgpKey, which the built-in pattern list shows without compiling it.
	pgpKeyExpr = `-----BEGIN PGP PRIVATE KEY BLOCK-----[\s\S]*?-----END PGP PRIVATE KEY BLOCK-----`
	// Expression of puttyKey, which the built-in pattern list shows without compiling it.
	puttyKeyExpr = `(?<![` + pyWord + `-])(?<head>Private-Lines:(?>[ \t]*)(?>[0-9]+)(?>[ \t]*)(?<eol>\r?\n|\\r\\n|\\n))` +
		`(?>(?:(?>[ \t]*)(?:(?>[0-9]+)(?:[|:]|\t)(?>[ \t]*))?(?>[A-Za-z0-9+/=]{16,})(?>[ \t]*)(?:\r?\n|\\r\\n|\\n)?)+)`
	// Expression of ageKey, which the built-in pattern list shows without compiling it.
	ageKeyExpr = `AGE-SECRET-KEY-1[0-9A-Z]{20,}`
)

var (
	// Complete PEM private key block.
	privateKey = compiled(privateKeyExpr)
	// Base64-encoded PEM block (e.g., kubeconfig client-key-data), whose decoded prefix confirms private key content.
	base64Key = compiled(`LS0tLS1CRUdJTi[A-Za-z0-9+/=]{60,}`)
	// PGP private key block (ends with BLOCK so PEM regex does not match it).
	pgpKey = compiled(pgpKeyExpr)
	// PuTTY .ppk private key body under its Private-Lines: header (supports CRLF, LF, JSON-escaped newlines, and line gutters).
	puttyKey = compiled2(puttyKeyExpr, regexp2.ExplicitCapture)
	// age secret key in bech32 format.
	ageKey = compiled(ageKeyExpr)
	// Single BEGIN/END armor line of a PEM private key.
	keyArmor = compiled(`-----(BEGIN|END)[A-Z ]*PRIVATE KEY-----`)
)

// keyBlocks masks PEM (full and partial), base64 PEM, PGP, PuTTY, and age private keys.
// Runs before prefix, flag, and connection-string passes so key body lines matching token prefixes or separators are not split.
func keyBlocks(text string) string {
	// Skip lazy scan unless both BEGIN and END delimiters are present.
	if strings.Contains(text, "-----BEGIN") && strings.Contains(text, "-----END") {
		text = privateKey().ReplaceAllLiteralString(text, keyMark)
	}
	if strings.Contains(text, "PRIVATE KEY-----") {
		text = partialKeys(text)
	}
	if strings.Contains(text, "LS0tLS1CRUdJTi") {
		text = base64Key().ReplaceAllStringFunc(text, func(blob string) string {
			if pemBlob(blob) {
				return keyMark
			}
			return blob
		})
	}
	if strings.Contains(text, "END PGP PRIVATE KEY BLOCK") {
		text = pgpKey().ReplaceAllLiteralString(text, keyMark)
	}
	if strings.Contains(text, "Private-Lines:") {
		text = sub(puttyKey(), text, func(m *regexp2.Match) string {
			head, _, _ := group(m, "head")
			eol, _, _ := group(m, "eol")
			return head + keyMark + eol
		})
	}
	if strings.Contains(text, "AGE-SECRET-KEY-1") {
		text = ageKey().ReplaceAllLiteralString(text, keyMark)
	}
	return text
}

// partialKeys masks base64 body lines adjacent to an unpaired BEGIN or END private key armor line
// (e.g., head/tail output of a key file) in linear time, dropping body lines and replacing the armor line with keyMark.
func partialKeys(text string) string {
	lines := strings.Split(text, "\n")
	drop := map[int]bool{}
	for i, line := range lines {
		armor := keyArmor().FindStringSubmatch(line)
		if armor == nil {
			continue
		}
		step := -1
		if armor[1] == "BEGIN" {
			step = 1
		}
		j := i + step
		if step < 0 && j > 0 && pemTrailer(lines[j]) && pemBody(lines[j-1]) {
			drop[j] = true
			j--
		}
		for j >= 0 && j < len(lines) && !drop[j] && pemBody(lines[j]) {
			drop[j] = true
			j += step
		}
		if step > 0 && i+1 < j && j < len(lines) && pemTrailer(lines[j]) && strings.HasSuffix(strings.TrimRightFunc(lines[j], strs.Space), "=") {
			drop[j] = true
		}
		if j != i+step {
			lines[i] = keyMark
		}
	}
	if len(drop) == 0 {
		return text
	}
	kept := lines[:0]
	for k, line := range lines {
		if !drop[k] {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// pemCore strips surrounding horizontal whitespace and trailing carriage returns from a line.
func pemCore(line string) string {
	return strings.Trim(strings.TrimRight(line, "\r"), " \t")
}

// pemBody reports whether line looks like a PEM base64 body line (>=16 base64 chars, excluding all-hex digests).
func pemBody(line string) bool {
	core := pemCore(line)
	if len(core) < 16 {
		return false
	}
	hex := true
	for i := 0; i < len(core); i++ {
		c := core[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return false
		}
		hex = hex && (c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F')
	}
	return !hex
}

// pemTrailer reports whether line is a short trailing PEM body line (1-15 base64 chars with up to 2 '=' padding, or bare '=' / '==').
func pemTrailer(line string) bool {
	core := pemCore(line)
	if core == "=" || core == "==" {
		return true
	}
	body := strings.TrimRight(core, "=")
	if n := len(core) - len(body); n > 2 || len(body) < 1 || len(body) > 15 {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	return true
}

// pemBlob reports whether a base64 blob decodes (using Python lenient base64 semantics) to a "-----BEGIN ... PRIVATE KEY" header.
func pemBlob(blob string) bool {
	padded := blob + strings.Repeat("=", (4-len(blob)%4)%4)
	var out []byte
	var left byte
	quad, pads := 0, 0
	ended := false
	for i := 0; i < len(padded) && !ended; i++ {
		c := padded[i]
		if c == '=' {
			if quad >= 2 {
				pads++
				ended = quad+pads >= 4
			}
			continue
		}
		v := base64Value(c)
		if v < 0 {
			continue
		}
		pads = 0
		b, emits := byte(0), true
		switch quad {
		case 0:
			left, emits = byte(v), false
		case 1:
			b, left = left<<2|byte(v)>>4, byte(v)&0x0f
		case 2:
			b, left = left<<4|byte(v)>>2, byte(v)&0x03
		case 3:
			b = left<<6 | byte(v)
		}
		// Decode full blob to validate length/padding while storing only the first 64 bytes for header inspection.
		if emits && len(out) < 64 {
			out = append(out, b)
		}
		quad = (quad + 1) % 4
	}
	if !ended && quad != 0 {
		return false
	}
	return bytes.HasPrefix(out, []byte("-----BEGIN")) && bytes.Contains(out, []byte("PRIVATE KEY"))
}

// base64Value returns the 6-bit value of a standard base64 character, or -1 if outside the alphabet.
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
