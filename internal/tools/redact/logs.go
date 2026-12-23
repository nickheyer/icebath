package redact

import (
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// Logged redacts text for log storage: strips invisible Unicode TAG characters first,
// force-redacts all secret shapes, profile secrets, and URL credentials/userinfo,
// applies any learned log mask, and neutralizes log-injection sequences (controls, timestamps, leading '{').
func Logged(text string) string {
	text = LogURLs(Text("", safetext.StripTags(text), Mode{Force: true}), false)
	if mask := learned.Load(); mask != nil {
		text = (*mask)(text)
	}
	return LogText(text)
}

// Optional callback applying runtime-learned secret masks in Logged (nil until log setup).
var learned atomic.Pointer[func(text string) string]

// Learned registers a callback to mask runtime-learned secrets in Logged after pattern passes.
func Learned(mask func(text string) string) {
	learned.Store(&mask)
}

// LogURLs masks URL credential query parameters and userinfo for logs while preserving hosts, paths, and public parameters.
// Returns text unchanged if off is true or no "://" is present.
func LogURLs(text string, off bool) string {
	if text == "" || off || !strings.Contains(text, "://") {
		return text
	}
	return strictURLs(text)
}

// LogLine flattens a single log message by replacing control and line-separator characters with spaces.
func LogLine(message string) string {
	return logSpaced(message, logUnsafe)
}

// LogText formats multiline log payloads as a single log record: replaces non-LF control/separator runes with spaces,
// breaks timestamps on continuation lines (replacing T/space with '_'), and indents leading '{' on continuation lines.
func LogText(text string) string {
	text = logSpaced(text, func(r rune) bool { return r != '\n' && logUnsafe(r) })
	first, rest, found := strings.Cut(text, "\n")
	if !found {
		return text
	}
	var b strings.Builder
	b.Grow(len(text) + 8)
	b.WriteString(first)
	for line := range strings.SplitSeq(rest, "\n") {
		b.WriteByte('\n')
		line = unstamped(line)
		if strings.HasPrefix(line, "{") {
			b.WriteByte(' ')
		}
		b.WriteString(line)
	}
	return b.String()
}

// logUnsafe reports whether r can split a log record (C0 controls, DEL, C1 NEL, U+2028, U+2029).
func logUnsafe(r rune) bool {
	return r <= 0x1f || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029
}

// logSpaced replaces runes matching unsafe with ASCII spaces while preserving invalid UTF-8 bytes.
func logSpaced(text string, unsafe func(r rune) bool) string {
	at := strings.IndexFunc(text, unsafe)
	if at < 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	b.WriteString(text[:at])
	for i := at; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if unsafe(r) {
			b.WriteByte(' ')
		} else {
			b.WriteString(text[i : i+size])
		}
		i += size
	}
	return b.String()
}

// unstamped breaks all YYYY-MM-DD[T ]HH:MM:SS timestamps (including overlapping ones) by replacing the separator with '_'.
func unstamped(line string) string {
	if !strings.ContainsAny(line, "T ") {
		return line
	}
	var r []rune
	var at []int
	for i, c := range line {
		r = append(r, c)
		at = append(at, i)
	}
	var breaks []int
	for k, c := range r {
		if (c == 'T' || c == ' ') && stampDate(r, k-10) && stampTime(r, k+1) {
			breaks = append(breaks, at[k])
		}
	}
	if len(breaks) == 0 {
		return line
	}
	out := []byte(line)
	for _, i := range breaks {
		out[i] = '_'
	}
	return string(out)
}

// stampDate reports whether r[i:] begins with a 4-2-2 decimal date.
func stampDate(r []rune, i int) bool {
	return stampRunes(r, i, "dddd-dd-dd")
}

// stampTime reports whether r[i:] begins with a 2:2:2 decimal time.
func stampTime(r []rune, i int) bool {
	return stampRunes(r, i, "dd:dd:dd")
}

// stampRunes reports whether r[i:] matches pattern shape ('d' matches any decimal digit).
func stampRunes(r []rune, i int, shape string) bool {
	if i < 0 || i+len(shape) > len(r) {
		return false
	}
	for j := 0; j < len(shape); j++ {
		c := r[i+j]
		if shape[j] == 'd' && !unicode.IsDigit(c) || shape[j] != 'd' && c != rune(shape[j]) {
			return false
		}
	}
	return true
}
