// Package safetext strips escape sequences, control characters, hidden TAG characters and bidi controls from text, and reveals hidden
// characters for review.
package safetext

import (
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// escapes matches ECMA-48 escape sequences and 7-bit/8-bit C1 control sequences (including mixed 7-bit/8-bit string terminators).
// Unterminated OSC/DCS/APC/PM/SOS sequences strip only their introducer prefix, and ESC followed by bytes outside 0x20-0x7E is preserved.
// It is compiled on first use.
var escapes = lazyRegexp(
	`(?:\x1b\]|\x{9d})[\s\S]*?(?:\x07|\x1b\\|\x{9c})|` +
		`(?:\x1b[PX^_]|[\x{90}\x{98}\x{9e}\x{9f}])[\s\S]*?(?:\x1b\\|\x{9c})|` +
		`(?:\x1b\[|\x{9b})[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]|` +
		`\x1b(?:[\x20-\x2f]+[\x30-\x7e]|[\x30-\x7e])|` +
		`[\x{80}-\x{9f}]`,
)

// scrubbed matches CSI sequences and OSC sequences (terminated or truncated at BEL, ESC, or EOF, e.g. from killed secret tools). It is
// compiled on first use.
var scrubbed = lazyRegexp(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?)`)

// StripANSI removes ANSI escape sequences and C1 controls from text, returning clean strings unchanged.
func StripANSI(text string) string {
	if !strings.ContainsFunc(text, escaping) {
		return text
	}
	return escapes().ReplaceAllLiteralString(text, "")
}

// escaping reports whether r is ESC or a C1 control.
func escaping(r rune) bool {
	return r == 0x1b || r >= 0x80 && r <= 0x9f
}

// ScrubANSI removes CSI and OSC sequences from secret-tool error output, including unterminated OSC payloads up to BEL, ESC, or EOF.
func ScrubANSI(text string) string {
	if !strings.ContainsRune(text, 0x1b) {
		return text
	}
	return scrubbed().ReplaceAllLiteralString(text, "")
}

// SanitizeDisplay returns text safe to show to a person by stripping ANSI sequences, normalizing CR/CRLF to LF,
// dropping C0 controls except TAB and LF (plus DEL), and replacing invalid UTF-8 bytes with U+FFFD.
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

// CleanText strips ANSI/C1 escape sequences, C0/DEL controls, bidirectional overrides/isolates, and hidden Unicode TAGs while
// normalizing CR/CRLF to LF and preserving tabs, newlines, and valid emoji tag/ZWJ sequences.
func CleanText(text string) string {
	return StripToolMetadata(SanitizeDisplay(text))
}

// control reports whether r requires SanitizeDisplay to rewrite text.
func control(r rune) bool {
	return r <= 0x08 || r >= 0x0b && r <= 0x1f || r >= 0x7f && r <= 0x9f
}

// bare reports whether r is a C0 control (excluding TAB, LF, and CR) or DEL left behind by StripANSI.
func bare(r rune) bool {
	return r <= 0x08 || r == 0x0b || r == 0x0c || r >= 0x0e && r <= 0x1f || r == 0x7f
}
