package redact

import (
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Text as a log file stores it. Its Unicode TAG characters go first, as a reader never sees them and one inside a token hides the token
// from the patterns. Then every secret is masked as a boundary that never hands one back masks it, the values held for every profile
// included, since the logs are shared by every profile: tokens keep only their ends, so a log reader can tell which key was used but
// can't use it. The credential parameters and user info of addresses are masked too, as a log file is kept and nobody follows a link in
// it, and when the logs are open every value they learned as a secret. Last, the text is kept from forging records: a control or line
// separator character becomes a space, and on every line after the first a time stamp is broken and a { that opens it is moved off its
// start, so the text stays one record however the logs are read
func Logged(text string) string {
	text = LogURLs(Text("", term.StripTags(text), Mode{Force: true}), false)
	if mask := learned.Load(); mask != nil {
		text = (*mask)(text)
	}
	return LogText(text)
}

// What masks the values the logs learned as secrets in every text Logged gives, nil before the logs open
var learned atomic.Pointer[func(text string) string]

// Has every text Logged gives masked by mask too, after the patterns: the values the logs learned as secrets of every profile
func Learned(mask func(text string) string) {
	learned.Store(&mask)
}

// Text bound for a log with the credential parameters of its addresses and their whole user info masked, their hosts, paths and public
// parameters kept. A log file is a place secrets stay, not a flow a user follows a link out of, so a magic link or a server address
// carrying a key in its query keeps none of it there. A text without an address, or one whose profile turned redaction off, is given back
// as it is
func LogURLs(text string, off bool) string {
	if text == "" || off || !strings.Contains(text, "://") {
		return text
	}
	return strictURLs(text)
}

// A message of one log record with every control character and every line separator a log reader breaks a line at made a space, so what
// it quotes can never start a record of its own
func LogLine(message string) string {
	return logSpaced(message, logUnsafe)
}

// A text bound for a log that may run over several lines, such as one with a stack or a program's output, kept as one record: every
// control character and line separator but the line break made a space, and on every line after the first each time stamp broken, its
// T or space between date and time made a _, and a { that opens the line moved off its start, as a log reader starts a record at a
// stamped line or at a line of JSON. The first line is left as it is, so a program's own stamped line still reads as the record it is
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

// Whether a log reader breaks a line at the character: a C0 control, DEL, the C1 next line, or the Unicode line and paragraph separators
func logUnsafe(r rune) bool {
	return r <= 0x1f || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029
}

// The text with every character unsafe says is unsafe made a space, every byte that is not UTF-8 kept as it is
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

// The line with every time stamp in it broken: each T or space that stands between a date, four digits, a dash, two, a dash and two, and
// a time, two digits, a colon, two, a colon and two, made a _. Stamps that overlap are each broken, as every candidate is judged on the
// line as written; a digit is any decimal digit, as Python's \d reads one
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

// Whether the runes from i on read as a date: four digits, a dash, two digits, a dash and two digits
func stampDate(r []rune, i int) bool {
	return stampRunes(r, i, "dddd-dd-dd")
}

// Whether the runes from i on read as a time: two digits, a colon, two digits, a colon and two digits
func stampTime(r []rune, i int) bool {
	return stampRunes(r, i, "dd:dd:dd")
}

// Whether the runes from i on follow the shape, where d stands for any decimal digit and every other character for itself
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
