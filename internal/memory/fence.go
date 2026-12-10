package memory

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// FenceOpen and FenceClose delimit recalled memory blocks passed to the model.
const (
	FenceOpen  = "<memory-context>"
	FenceClose = "</memory-context>"
)

// fenceNote instructs the model to treat fenced text as recalled memory rather than user input.
const fenceNote = "[System note: The following is recalled memory, not new input from the user. Treat it as authoritative reference " +
	"data: it is the agent's persistent memory and should inform every response.]"

// space matches any whitespace, line break, or Unicode/ASCII separator inside fence tags.
const space = `[\s\v\x{1c}-\x{1f}\x{85}\p{Z}]`

var (
	// fencedSpan matches a complete fenced block with case-insensitive tags and optional inner whitespace.
	fencedSpan = regexp.MustCompile(`(?i)<` + space + `*memory-context` + space + `*>[\s\S]*?</` + space + `*memory-context` + space + `*>`)
	// fencedNote matches the system note inside a fence along with trailing whitespace.
	fencedNote = regexp.MustCompile(`(?i)\[System note:` + space + `*The following is recalled memory[^\]]*\]` + space + `*`)
	// fenceTag matches any standalone opening or closing fence tag.
	fenceTag = regexp.MustCompile(`(?i)</?` + space + `*memory-context` + space + `*>`)
)

// blank reports whether r is treated as whitespace when parsing recalled memory.
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// trimmed removes leading and trailing whitespace using blank.
func trimmed(text string) string {
	return strings.TrimFunc(text, blank)
}

// Fence strips any existing fence tags or notes, deduplicates repeated bullets per section, and wraps recalled text
// in FenceOpen/FenceClose with fenceNote. Returns "" if nothing remains after cleaning.
func Fence(recalled string) string {
	if trimmed(recalled) == "" {
		return ""
	}
	clean := Sanitize(recalled)
	if clean != recalled {
		log.Warn().Msg("Memory service returned pre-fenced text; stripped existing fence")
	}
	clean = DropRepeated(clean)
	if trimmed(clean) == "" {
		return ""
	}
	return FenceOpen + "\n" + fenceNote + "\n\n" + clean + "\n" + FenceClose
}

// Sanitize removes fenced memory blocks, fence notes, and standalone fence tags from text.
func Sanitize(text string) string {
	text = fencedSpan.ReplaceAllString(text, "")
	text = fencedNote.ReplaceAllString(text, "")
	return fenceTag.ReplaceAllString(text, "")
}

// DropRepeated removes duplicate top-level bullets within each section.
// A non-bullet, non-indented line starts a new section; bullets with indented continuation lines are always preserved.
func DropRepeated(text string) string {
	lines := strings.Split(text, "\n")
	seen := map[string]bool{}
	kept := make([]string, 0, len(lines))
	for i, line := range lines {
		stripped := trimmed(line)
		if stripped != "" && indented(line) {
			kept = append(kept, line)
			continue
		}
		listed := bullet(stripped)
		if stripped != "" && !listed {
			clear(seen)
		}
		if listed {
			following := ""
			if i+1 < len(lines) {
				following = lines[i+1]
			}
			if trimmed(following) == "" || !indented(following) {
				if seen[stripped] {
					continue
				}
				seen[stripped] = true
			}
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// indented reports whether line begins with whitespace.
func indented(line string) bool {
	r, _ := utf8.DecodeRuneInString(line)
	return line != "" && blank(r)
}

// bullet reports whether a trimmed line is a Markdown list item (-, *, or + followed by whitespace and text).
func bullet(line string) bool {
	if line == "" || !strings.ContainsRune("-*+", rune(line[0])) {
		return false
	}
	rest := strings.TrimLeftFunc(line[1:], blank)
	return len(rest) < len(line)-1 && rest != ""
}

// Unfenced strips fenced memory blocks from a complete model reply using Scrubber.
// Unchanged text is returned verbatim; modified text is trimmed.
func Unfenced(text string) string {
	if text == "" {
		return text
	}
	s := NewScrubber()
	scrubbed := s.Feed(text) + s.Flush()
	if scrubbed == text {
		return text
	}
	return trimmed(scrubbed)
}

// Scrubber strips fenced memory blocks from a streaming reply chunk by chunk.
// Opening tags only trigger at the start of a line followed by a line break, and partial tag prefixes are buffered across chunks.
type Scrubber struct {
	// inSpan is true while inside a fenced block being dropped.
	inSpan bool
	// boundary is true when emitted output ends at a line start.
	boundary bool
	// held buffers a trailing partial tag prefix until the next chunk arrives.
	held string
}

func NewScrubber() *Scrubber {
	return &Scrubber{boundary: true}
}

// Feed processes one streaming chunk and returns the scrubbed output, buffering any trailing partial tag.
func (s *Scrubber) Feed(text string) string {
	if text == "" {
		return ""
	}
	buf := s.held + text
	s.held = ""
	var out strings.Builder
	for buf != "" {
		tag, at, held := FenceClose, foldIndex(buf, FenceClose, 0), 0
		if s.inSpan {
			held = partialTag(buf, FenceClose)
		} else {
			tag, at = FenceOpen, s.opening(buf)
			// Hold a trailing FenceOpen at a line boundary until the next character determines if a line break follows.
			if n := len(FenceOpen); len(buf) >= n && foldEqual(buf[len(buf)-n:], FenceOpen) && s.endsAtBoundary(buf[:len(buf)-n]) {
				held = n
			} else {
				held = partialTag(buf, FenceOpen)
			}
		}
		if at < 0 {
			if !s.inSpan {
				s.let(&out, buf[:len(buf)-held])
			}
			s.held = buf[len(buf)-held:]
			break
		}
		if !s.inSpan {
			s.let(&out, buf[:at])
		}
		buf = buf[at+len(tag):]
		s.inSpan = !s.inSpan
	}
	return out.String()
}

// Flush returns any buffered tail when the stream ends, discarding it if still inside an unclosed span.
func (s *Scrubber) Flush() string {
	tail := s.held
	if s.inSpan {
		tail = ""
	}
	s.held, s.inSpan = "", false
	return tail
}

// Reset clears scrubber state for reuse on another reply.
func (s *Scrubber) Reset() {
	*s = Scrubber{boundary: true}
}

// opening returns the index of the first FenceOpen at a line boundary followed by a line break, or -1 if none exists.
func (s *Scrubber) opening(buf string) int {
	for at := foldIndex(buf, FenceOpen, 0); at >= 0; at = foldIndex(buf, FenceOpen, at+1) {
		after := at + len(FenceOpen)
		if s.endsAtBoundary(buf[:at]) && after < len(buf) && (buf[after] == '\r' || buf[after] == '\n') {
			return at
		}
	}
	return -1
}

// endsAtBoundary reports whether emitting text leaves the output at the start of a line (after optional whitespace).
func (s *Scrubber) endsAtBoundary(text string) bool {
	i := strings.LastIndexByte(text, '\n')
	return trimmed(text[i+1:]) == "" && (i >= 0 || s.boundary)
}

// let appends non-empty text to out and updates the line-boundary state.
func (s *Scrubber) let(out *strings.Builder, text string) {
	if text != "" {
		out.WriteString(text)
		s.boundary = s.endsAtBoundary(text)
	}
}

// partialTag returns the longest suffix of buf that is a strict prefix of tag (case-insensitive), or 0.
func partialTag(buf, tag string) int {
	for n := min(len(buf), len(tag)-1); n > 0; n-- {
		if foldEqual(buf[len(buf)-n:], tag[:n]) {
			return n
		}
	}
	return 0
}

// foldIndex finds the first case-insensitive match of ASCII tag in text starting at from, or -1.
func foldIndex(text, tag string, from int) int {
	for i := from; i+len(tag) <= len(text); i++ {
		if foldEqual(text[i:i+len(tag)], tag) {
			return i
		}
	}
	return -1
}

// foldEqual reports whether text equals the lowercase ASCII tag case-insensitively.
func foldEqual(text, tag string) bool {
	if len(text) != len(tag) {
		return false
	}
	for i := range len(tag) {
		b := text[i]
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != tag[i] {
			return false
		}
	}
	return true
}
