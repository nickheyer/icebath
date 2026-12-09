package term

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// escapes matches one ECMA-48 sequence: a CSI, an OSC ended by BEL or ST, a DCS, SOS, PM or APC string ended by ST, an nF escape, a
// single Fp, Fe or Fs escape, an 8-bit CSI or OSC, or any other C1 control. The first alternative that matches wins, so an OSC with no
// terminator matches the single escape and loses only its ESC ] pair, and an ESC before a character outside 0x20 to 0x7E stays.
var escapes = regexp.MustCompile(`\x1b(?:\[[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]|\][\s\S]*?(?:\x07|\x1b\\)|[PX^_][\s\S]*?\x1b\\|` +
	`[\x20-\x2f]+[\x30-\x7e]|[\x30-\x7e])|\x{9b}[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]|\x{9d}[\s\S]*?(?:\x07|\x{9c})|[\x{80}-\x{9f}]`)

// scrubbed matches a CSI, and an OSC with or without its BEL or ST terminator. An OSC with no terminator runs up to the next BEL or
// ESC, or up to the end, because a secret manager tool killed in the middle of a write leaves one open.
var scrubbed = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?)`)

// StripANSI returns text without its ANSI escape sequences and C1 controls, so they never reach a model, which would copy them into
// the files it writes. Text with no ESC and no C1 control returns unchanged.
func StripANSI(text string) string {
	if !strings.ContainsFunc(text, escaping) {
		return text
	}
	return escapes.ReplaceAllLiteralString(text, "")
}

// escaping reports whether r is ESC or a C1 control, the characters every match of escapes starts with
func escaping(r rune) bool {
	return r == 0x1b || r >= 0x80 && r <= 0x9f
}

// ScrubANSI returns text without its CSI and OSC sequences, for the error text a secret manager tool writes. An OSC that has no
// terminator goes together with the text after it, up to the next BEL or ESC, where StripANSI removes only the ESC ] pair.
func ScrubANSI(text string) string {
	if !strings.ContainsRune(text, 0x1b) {
		return text
	}
	return scrubbed.ReplaceAllLiteralString(text, "")
}

// SanitizeDisplay returns stored or untrusted text that is safe to echo to a terminal, so a replayed message cannot clear the screen,
// retitle the window, move the cursor or restyle the lines around it. It removes what StripANSI removes, turns CR LF and a lone CR
// into LF so a carriage return cannot write over a line and hide it, and then drops every C0 control except TAB and LF, and DEL. A
// byte that is not valid UTF-8 becomes U+FFFD, so a raw 8-bit control byte never reaches the terminal. Text with no control character
// and no invalid byte returns unchanged.
func SanitizeDisplay(text string) string {
	if utf8.ValidString(text) && !strings.ContainsFunc(text, control) {
		return text
	}
	text = StripANSI(text)
	if strings.Contains(text, "\r") {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	}
	return strings.Map(func(r rune) rune {
		if bare(r) {
			return -1
		}
		return r
	}, text)
}

// control reports whether r makes SanitizeDisplay rewrite text: a C0 control other than TAB and LF, DEL, or a C1 control
func control(r rune) bool {
	return r <= 0x08 || r >= 0x0b && r <= 0x1f || r >= 0x7f && r <= 0x9f
}

// bare reports whether r is a C0 control other than TAB, LF and CR, or DEL. StripANSI leaves these characters in place, and on a
// terminal they still ring the bell, move the cursor back or cut the text short.
func bare(r rune) bool {
	return r <= 0x08 || r == 0x0b || r == 0x0c || r >= 0x0e && r <= 0x1f || r == 0x7f
}
