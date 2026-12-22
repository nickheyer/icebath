// Package silence decides when a reply is the agent's choice to say nothing: the exact rule for chat replies, the rule for a reply
// still being streamed, the looser rule for unattended runs, and the narration a model writes in place of a marker.
package silence

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Marker is the token the agent is told to answer with, alone, when a message needs no reply.
const Marker = "[SILENT]"

// markers are the whole replies that mean the agent chose to say nothing, in canonical form. A model that does not think in English
// translates the marker, so the translated forms are carried too, and "[审核]" is a label a scheduled run drifted to as its whole reply.
var markers = []string{Marker, "SILENT", "NO_REPLY", "NO REPLY", "[静默]", "静默", "[沉默]", "沉默", "[审核]", "审核"}

// limit is the most runes a reply can have and still be read as a marker, with stray punctuation around it.
const limit = 64

// space reports whether r is white space as a model's text is split into words: Unicode white space and the four ASCII separator
// controls, which break words and lines the same way.
func space(r rune) bool {
	return unicode.IsSpace(r) || r >= '\x1c' && r <= '\x1f'
}

// trim removes white space from both ends of text.
func trim(text string) string {
	return strings.TrimFunc(text, space)
}

// breaks reports whether r ends a line: line feeds and carriage returns, vertical tabs and form feeds, the separator controls, the next
// line control and the Unicode line and paragraph separators.
func breaks(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// unformatted drops Unicode format characters (zero-width spaces and joiners, byte order marks, bidirectional marks, soft hyphens), which
// are not white space, so a model pasting one into a marker would otherwise turn it into prose.
func unformatted(text string) string {
	if !strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
		return text
	}
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, text)
}

// canonical uppercases text without format characters, joins its runs of white space, and drops white space just inside square
// brackets, so "[ SILENT ]" reads as "[SILENT]" while the space after a marker and before a note stays.
func canonical(text string) string {
	text = strings.Join(strings.FieldsFunc(strings.ToUpper(unformatted(text)), space), " ")
	return strings.ReplaceAll(strings.ReplaceAll(text, "[ ", "["), " ]", "]")
}

// edge reports whether r is punctuation or a symbol that may surround a marker, such as the backticks of a marker written as code.
// Square brackets are structure, so a damaged "[SILENT" never reads as "SILENT".
func edge(r rune) bool {
	return r != '[' && r != ']' && (unicode.IsPunct(r) || unicode.IsSymbol(r))
}

// depunctuated strips edge punctuation and symbols such as ".NO_REPLY", "*NO_REPLY*" or "`[SILENT]`" from both ends of text.
func depunctuated(text string) string {
	return trim(strings.TrimFunc(text, edge))
}

// forms returns the canonical forms of text when it is short enough to be a marker, or nil when it is not a candidate at all.
func forms(text string) []string {
	text = trim(text)
	// The byte length rules out a long reply without walking it, so a reply still being streamed is not counted on every chunk.
	if text == "" || len(text) > limit*utf8.UTFMax || utf8.RuneCountInString(text) > limit {
		return nil
	}
	if bare := depunctuated(text); bare != text {
		return []string{canonical(text), canonical(bare)}
	}
	return []string{canonical(text)}
}

// Is reports whether text is nothing but a marker. Text that only mentions one is a reply, and blank text is not silence: that is
// the empty reply failure.
func Is(text string) bool {
	return slices.ContainsFunc(forms(text), func(form string) bool { return slices.Contains(markers, form) })
}

// SoFar reports whether text, a reply still being written, could still grow into a marker, so a stream never shows a marker it later
// takes back. An exact marker counts too until the reply ends.
func SoFar(text string) bool {
	return slices.ContainsFunc(forms(text), func(form string) bool {
		return form != "" && slices.ContainsFunc(markers, func(marker string) bool { return strings.HasPrefix(marker, form) })
	})
}

// lastLine splits text, ignoring trailing white space, into what precedes its last line and that line.
func lastLine(text string) (before, line string) {
	text = strings.TrimRightFunc(text, space)
	at := strings.LastIndexByte(text, '\n')
	if at < 0 {
		return "", text
	}
	return strings.TrimRightFunc(text[:at], space), text[at+1:]
}

// Ending reports whether the last line of a reply still being written could still become a marker that closes the reply.
func Ending(text string) bool {
	before, line := lastLine(text)
	return trim(before) != "" && SoFar(line)
}

// Unmarked drops a marker that closes a real reply on a line of its own: the agent answered, then said it had nothing to add. A bare
// marker is returned unchanged, since that is the silence verdict Is makes, and a marker inside a line is prose.
func Unmarked(text string) string {
	if before, line := lastLine(text); trim(before) != "" && Is(line) {
		return before
	}
	return text
}

// Spoken returns what a reply delivers: nothing for a bare marker, and the reply without a marker that closes it on a line of its own.
func Spoken(text string) string {
	if Is(text) {
		return ""
	}
	return Unmarked(text)
}

// Speakable returns how much of a reply still being written is safe to show or speak: nothing while all of it could become a marker,
// and everything before its last line while that line could become a closing one.
func Speakable(text string) string {
	if SoFar(text) {
		return ""
	}
	if before, line := lastLine(text); trim(before) != "" && SoFar(line) {
		return before
	}
	return text
}

// Hold gates the deltas of a live reply that may be, or end in, a marker. Its zero value is ready to use.
type Hold struct {
	text strings.Builder
	sent int
}

// Feed adds delta to the reply and returns the part that is newly safe to show.
func (h *Hold) Feed(delta string) string {
	h.text.WriteString(delta)
	return h.release(len(Speakable(h.text.String())))
}

// Finish returns the rest of what the completed reply delivers, so a held line that never became a marker ("NO problem") still
// arrives in full.
func (h *Hold) Finish() string {
	return h.release(len(Spoken(h.text.String())))
}

// Reset forgets the reply fed so far, for a reply that starts over.
func (h *Hold) Reset() {
	h.text.Reset()
	h.sent = 0
}

// release returns the reply text between what was already released and upto.
func (h *Hold) release(upto int) string {
	if upto <= h.sent {
		return ""
	}
	text := h.text.String()
	out := text[h.sent:upto]
	h.sent = upto
	return out
}

// codeWrapped peels a markdown code fence around the whole of text, then matching runs of backticks around it.
func codeWrapped(text string) string {
	text = trim(text)
	if len(text) >= 6 && strings.HasPrefix(text, "```") && strings.HasSuffix(text, "```") {
		inner := text[3 : len(text)-3]
		// The first line of a fence is its info string.
		if _, body, ok := strings.Cut(inner, "\n"); ok {
			inner = body
		}
		text = trim(inner)
	}
	for len(text) >= 2 && text[0] == '`' && text[len(text)-1] == '`' {
		text = trim(strings.Trim(text, "`"))
	}
	return text
}

// leadingCode returns the content of an inline code span that opens text, such as the marker in "`[SILENT]` nothing new", or text
// unchanged when there is none. A span that crosses a line is a fenced block, so a code block that opens with a marker is content.
func leadingCode(text string) string {
	if !strings.HasPrefix(text, "`") {
		return text
	}
	run := len(text) - len(strings.TrimLeft(text, "`"))
	end := strings.Index(text[run:], strings.Repeat("`", run))
	if end < 0 || strings.Contains(text[run:run+end], "\n") {
		return text
	}
	return trim(text[run : run+end])
}

// damagedShape is one bracketed token and nothing else, with its closing bracket optional, so a damaged marker followed by prose never
// matches. White space is every rune space accepts, which the regular expression class \s alone does not cover.
var damagedShape = lazyRegexp(`^\[[\s\v\x1c-\x1f\x{85}\p{Z}]*([^\s\v\x1c-\x1f\x{85}\p{Z}\[\]]*)[\s\v\x1c-\x1f\x{85}\p{Z}]*(\]?)$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// silentLetters are the letters of the marker word, compared with a damaged marker's.
const silentLetters = "silent"

// oneEdit reports whether a and b differ by at most one dropped, extra, replaced or swapped letter.
func oneEdit(a, b string) bool {
	x, y := []rune(a), []rune(b)
	if len(x) > len(y) {
		x, y = y, x
	}
	switch len(y) - len(x) {
	case 0:
		var diffs []int
		for i := range x {
			if x[i] != y[i] {
				diffs = append(diffs, i)
			}
		}
		return len(diffs) <= 1 || len(diffs) == 2 && diffs[1] == diffs[0]+1 && x[diffs[0]] == y[diffs[1]] && x[diffs[1]] == y[diffs[0]]
	case 1:
		for i := range y {
			if string(y[:i])+string(y[i+1:]) == string(x) {
				return true
			}
		}
	}
	return false
}

// damaged reports whether the whole of text is the marker damaged in transit or by the model's own typing: one bracketed token whose
// letters are within one edit of "silent", or an unclosed truncation of the marker such as "[" or "[SIL". "[URGENT]", "[SILVER]" and a
// damaged marker followed by words are not that shape.
func damaged(text string) bool {
	form := strings.ToLower(norm.NFKC.String(unformatted(text)))
	form = depunctuated(codeWrapped(form))
	if utf8.RuneCountInString(form) > limit {
		return false
	}
	shape := damagedShape().FindStringSubmatch(form)
	if shape == nil {
		return false
	}
	letters, closed := shape[1], shape[2] != ""
	return !closed && strings.HasPrefix(silentLetters, letters) || oneEdit(letters, silentLetters)
}

// Autonomous reports whether text is silence by the looser rule for runs nobody watches, such as scheduled jobs and webhooks. Models
// there reliably add a short note, so a marker on its own first or last line, or a bracketed marker that opens the text ("[SILENT] No
// changes detected"), also counts, as does a whole reply that is a damaged marker. A marker buried in a sentence is still delivered,
// and a bare "Silent retry succeeded" is not swallowed, since only a bracketed marker opens a note.
func Autonomous(text string) bool {
	text = trim(unformatted(text))
	if text == "" {
		return false
	}
	opening := canonical(leadingCode(text))
	for _, marker := range markers {
		if strings.HasPrefix(marker, "[") && strings.HasPrefix(opening, marker) {
			return true
		}
	}
	if damaged(text) {
		return true
	}
	lines := slices.DeleteFunc(strings.FieldsFunc(text, breaks), func(line string) bool { return trim(line) == "" })
	for _, candidate := range []string{text, lines[0], lines[len(lines)-1]} {
		if Is(candidate) || Is(codeWrapped(candidate)) {
			return true
		}
	}
	return false
}

// narration matches text that is only a model narrating its silence, such as "*(silent)*", "_no reply_", a muted speaker emoji, a bare
// period or an ellipsis, with optional emphasis around it.
var narration = lazyRegexp("(?i)^[\\s*_~`]*\\(?\\s*(silent|silence|no\\s+response|no\\s+reply)\\s*\\.?\\)?[\\s*_~`]*$" +
	"|^[\\s*_~`]*[\U0001F507.\u2026]+[\\s*_~`]*$")

// Narration reports whether text is only a narration of silence. In chats where bots answer one another, such a reply bounces back and
// forth until a model fails, so it is dropped before it reaches the chat app.
func Narration(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && utf8.RuneCountInString(text) <= limit && narration().MatchString(text)
}
