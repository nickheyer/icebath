package memory

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// Tags of the fence recalled memory is wrapped in for the model
const (
	FenceOpen  = "<memory-context>"
	FenceClose = "</memory-context>"
)

// What the fence tells the model of the text inside it
const fenceNote = "[System note: The following is recalled memory, not new input from the user. Treat it as authoritative reference " +
	"data: it is the agent's persistent memory and should inform every response.]"

// Whitespace as a recall is read: every space, line break and separator, the information separators among them
const space = `[\s\v\x{1c}-\x{1f}\x{85}\p{Z}]`

var (
	// A whole fenced span, its tags in any case and with spaces inside them
	fencedSpan = regexp.MustCompile(`(?i)<` + space + `*memory-context` + space + `*>[\s\S]*?</` + space + `*memory-context` + space + `*>`)
	// The note the fence carries for the model, and the space after it
	fencedNote = regexp.MustCompile(`(?i)\[System note:` + space + `*The following is recalled memory[^\]]*\]` + space + `*`)
	// A tag of the fence left on its own
	fenceTag = regexp.MustCompile(`(?i)</?` + space + `*memory-context` + space + `*>`)
)

// Whether the rune is whitespace as a recall is read
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// Text without the whitespace at either end
func trimmed(text string) string {
	return strings.TrimFunc(text, blank)
}

// Recalled memory fenced for the model: the fence a service already put around it taken off, a bullet a section already states dropped,
// then wrapped in the fence with the note that tells the model it is recalled data and not the user's words. Empty for a recall that holds
// nothing once cleaned
func Fence(recalled string) string {
	if trimmed(recalled) == "" {
		return ""
	}
	clean := Sanitize(recalled)
	if clean != recalled {
		log.Warn().Msg("A memory service returned recalled text that was already fenced, so the fence was removed from it")
	}
	clean = DropRepeated(clean)
	if trimmed(clean) == "" {
		return ""
	}
	return FenceOpen + "\n" + fenceNote + "\n\n" + clean + "\n" + FenceClose
}

// Text without recalled memory: every whole fenced span, the fence's note and any tag of the fence left on its own, in any case and with
// spaces inside the tags
func Sanitize(text string) string {
	text = fencedSpan.ReplaceAllString(text, "")
	text = fencedNote.ReplaceAllString(text, "")
	return fenceTag.ReplaceAllString(text, "")
}

// A recall without the bullets a section of it already states. A section starts at every line at the start of a line that is no bullet,
// such as a heading, a rule or prose. A line indented under a bullet carries on that bullet and is always kept, and a bullet that carries
// such lines is never dropped and never counts as stated, as two entries may share a first line and differ under it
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

// Whether the line starts with whitespace
func indented(line string) bool {
	r, _ := utf8.DecodeRuneInString(line)
	return line != "" && blank(r)
}

// Whether the trimmed line is a bullet of a list: a dash, a star or a plus, whitespace, then something
func bullet(line string) bool {
	if line == "" || !strings.ContainsRune("-*+", rune(line[0])) {
		return false
	}
	rest := strings.TrimLeftFunc(line[1:], blank)
	return len(rest) < len(line)-1 && rest != ""
}

// A finished reply without the recalled memory it repeats, read the way a stream of it is: a fenced span counts only where its opening
// tag stands on a line of its own, so prose that names the tag is kept, and a span left open drops the rest. Text it did not change comes
// back as it was given, text it changed without the whitespace at either end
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

// Scrubber takes recalled memory out of a reply as it streams, piece by piece. A fenced span is dropped whole even where a piece ends
// inside one of its tags: what may be the start of a tag is held back until the next piece tells. An opening tag counts only where it
// starts a line and a line break follows it. One per reply of the model, flushed when the reply ends
type Scrubber struct {
	// Inside a fenced span, whose text is dropped
	inSpan bool
	// What was let through so far ends at the start of a line
	boundary bool
	// What may be the start of a tag, held for the next piece
	held string
}

func NewScrubber() *Scrubber {
	return &Scrubber{boundary: true}
}

// What of the piece is let through, what may be the start of a tag held for the next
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
			// An opening tag at the end of the piece waits for the character that says whether it stands on a line of its own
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

// What was held back when the reply ends: dropped inside a span left open, as leaking recalled memory is worse than a cut answer
func (s *Scrubber) Flush() string {
	tail := s.held
	if s.inSpan {
		tail = ""
	}
	s.held, s.inSpan = "", false
	return tail
}

// Starts over for another reply
func (s *Scrubber) Reset() {
	*s = Scrubber{boundary: true}
}

// Where an opening tag that starts a fenced span stands in the text: at the start of a line, a line break after it. -1 for none
func (s *Scrubber) opening(buf string) int {
	for at := foldIndex(buf, FenceOpen, 0); at >= 0; at = foldIndex(buf, FenceOpen, at+1) {
		after := at + len(FenceOpen)
		if s.endsAtBoundary(buf[:at]) && after < len(buf) && (buf[after] == '\r' || buf[after] == '\n') {
			return at
		}
	}
	return -1
}

// Whether letting the text through leaves the reply at the start of a line: nothing but whitespace after its last line break, or with
// no line break in it, nothing but whitespace after a start of a line
func (s *Scrubber) endsAtBoundary(text string) bool {
	i := strings.LastIndexByte(text, '\n')
	return trimmed(text[i+1:]) == "" && (i >= 0 || s.boundary)
}

// Lets the text through
func (s *Scrubber) let(out *strings.Builder, text string) {
	if text != "" {
		out.WriteString(text)
		s.boundary = s.endsAtBoundary(text)
	}
}

// Length of the longest end of the text that begins the tag, in any case, shorter than the whole tag. 0 for none
func partialTag(buf, tag string) int {
	for n := min(len(buf), len(tag)-1); n > 0; n-- {
		if foldEqual(buf[len(buf)-n:], tag[:n]) {
			return n
		}
	}
	return 0
}

// Where the tag first stands in the text from the offset on, in any case. -1 when it is not there. The tags are ASCII, so no byte of
// another character matches them
func foldIndex(text, tag string, from int) int {
	for i := from; i+len(tag) <= len(text); i++ {
		if foldEqual(text[i:i+len(tag)], tag) {
			return i
		}
	}
	return -1
}

// Whether the text is the lower case ASCII tag in any case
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
