package redact

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a private key block, whole or partial, shows as
const keyMark = "[REDACTED PRIVATE KEY]"

var (
	// A whole PEM private key block
	privateKey = regexp.MustCompile(`-----BEGIN[A-Z ]*PRIVATE KEY-----[\s\S]*?-----END[A-Z ]*PRIVATE KEY-----`)
	// A base64 encoded PEM block, as kubeconfig's client-key-data and the *_b64 fields around it carry one; the name is no sure sign, so
	// the payload decides
	base64Key = regexp.MustCompile(`LS0tLS1CRUdJTi[A-Za-z0-9+/=]{60,}`)
	// A PGP private key block, whose armour ends in BLOCK so the PEM pattern never matches it
	pgpKey = regexp.MustCompile(`-----BEGIN PGP PRIVATE KEY BLOCK-----[\s\S]*?-----END PGP PRIVATE KEY BLOCK-----`)
	// The body of a PuTTY .ppk private key under its Private-Lines: header, which stays. Lines end in CRLF as Windows writes them, LF, or a
	// JSON escaped \n or \r\n, and may carry the line number gutter of a file read
	puttyKey = regexp2.MustCompile(`(?<![`+pyWord+`-])(?<head>Private-Lines:(?>[ \t]*)(?>[0-9]+)(?>[ \t]*)(?<eol>\r?\n|\\r\\n|\\n))`+
		`(?>(?:(?>[ \t]*)(?:(?>[0-9]+)(?:[|:]|\t)(?>[ \t]*))?(?>[A-Za-z0-9+/=]{16,})(?>[ \t]*)(?:\r?\n|\\r\\n|\\n)?)+)`,
		regexp2.ExplicitCapture)
	// An age secret key, bech32
	ageKey = regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]{20,}`)
	// One armor line of a PEM private key
	keyArmor = regexp.MustCompile(`-----(BEGIN|END)[A-Z ]*PRIVATE KEY-----`)
)

// Text with every private key block masked: PEM, a print of part of one, base64 PEM, PGP, PuTTY and age. It runs before the token
// passes, as a body line holding a token prefix (gAAAA) would otherwise be masked as a token and end the partial key's run there, and
// before the flag and connection string passes, which stop a value at a blank and would break AccountKey=-----BEGIN off its body
func keyBlocks(text string) string {
	// No END, no whole block: the lazy scan is skipped
	if strings.Contains(text, "-----BEGIN") && strings.Contains(text, "-----END") {
		text = privateKey.ReplaceAllLiteralString(text, keyMark)
	}
	if strings.Contains(text, "PRIVATE KEY-----") {
		text = partialKeys(text)
	}
	if strings.Contains(text, "LS0tLS1CRUdJTi") {
		text = base64Key.ReplaceAllStringFunc(text, func(blob string) string {
			if pemBlob(blob) {
				return keyMark
			}
			return blob
		})
	}
	if strings.Contains(text, "END PGP PRIVATE KEY BLOCK") {
		text = pgpKey.ReplaceAllLiteralString(text, keyMark)
	}
	if strings.Contains(text, "Private-Lines:") {
		text = sub(puttyKey, text, func(m *regexp2.Match) string {
			head, _, _ := group(m, "head")
			eol, _, _ := group(m, "eol")
			return head + keyMark + eol
		})
	}
	if strings.Contains(text, "AGE-SECRET-KEY-1") {
		text = ageKey.ReplaceAllLiteralString(text, keyMark)
	}
	return text
}

// Text with the base64 body run next to a lone armor line of a private key masked: a print of the head of a key file keeps BEGIN and the
// body, one of its tail the body and END, so the whole block pattern never matches and the body would show. From a BEGIN line the run is
// walked forward, from an END line back, line by line rather than by a pattern, so a megabyte blob with a stray armor line stays linear.
// The lines of the run are dropped and the armor line becomes the mark; a key's last body line can be short (ed25519 with a comment ends
// on QFBgc=, ecdsa on a bare ==), which goes with the run when a body line stands before it. Forward, a short line after the run goes only
// when it is padded, as an unpadded word there is output (echo $?, done). A body with no armor at all is no shape any pass sees
func partialKeys(text string) string {
	lines := strings.Split(text, "\n")
	drop := map[int]bool{}
	for i, line := range lines {
		armor := keyArmor.FindStringSubmatch(line)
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

// The line without the blanks and tabs at either end and its carriage return
func pemCore(line string) string {
	return strings.Trim(strings.TrimRight(line, "\r"), " \t")
}

// Whether a line, its carriage return aside, is a base64 body line of a key: sixteen base64 characters or more, blanks around, and not
// all hex, as a hex line is a digest in docs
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

// Whether a line, its carriage return aside, is the short last line of a key's body: one to fifteen base64 characters and up to two =, or
// a bare = or ==, blanks around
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

// Whether a base64 blob decodes to a PEM private key: the first 64 bytes start with -----BEGIN and hold PRIVATE KEY. The blob is padded to
// a whole quad and decoded as Python's lenient base64 decoder does: a byte outside the alphabet is skipped, a pad that completes a quad
// ends the input, a pad anywhere else is skipped, and input that ends inside a quad is no base64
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
		// Only the head is read, while the whole blob is walked to know it decodes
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

// Value of a character of the standard base64 alphabet, -1 for one outside it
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
