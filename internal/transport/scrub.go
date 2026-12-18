package transport

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// ThinkTags lists XML-style tag names used by models to wrap inline reasoning text.
var ThinkTags = []string{"think", "thinking", "reasoning", "thought", "REASONING_SCRATCHPAD", "思考", "反思", "推理", "推敲", "mm:think"}

// tagSet holds ThinkTags as lowercase opening and closing rune tags and the patterns matching them.
type tagSet struct {
	open, close, all [][]rune
	// Rune length of the longest tag in all.
	longest int
	// Closing tags with their trailing whitespace, matched case-insensitively.
	orphanClose *regexp.Regexp
	// Closed blocks of each tag, capturing the text inside.
	inline []*regexp.Regexp
}

// reasoningTags builds the tagSet from ThinkTags on first use and returns the same set on every call.
var reasoningTags = sync.OnceValue(func() *tagSet {
	t := &tagSet{}
	var closers []string
	for _, name := range ThinkTags {
		lower := strings.ToLower(name)
		t.open = append(t.open, []rune("<"+lower+">"))
		t.close = append(t.close, []rune("</"+lower+">"))
		closers = append(closers, regexp.QuoteMeta("</"+lower+">"))
		t.inline = append(t.inline, regexp.MustCompile(`(?is)<`+regexp.QuoteMeta(name)+`>(.*?)</`+regexp.QuoteMeta(name)+`>`))
	}
	t.all = append(slices.Clone(t.open), t.close...)
	for _, tag := range t.all {
		t.longest = max(t.longest, len(tag))
	}
	t.orphanClose = regexp.MustCompile("(?i)(?:" + strings.Join(closers, "|") + ")[ \t\n\r]*")
	return t
})

// InlineReasoning extracts unique trimmed reasoning blocks from text, joined by blank lines.
func InlineReasoning(text string) string {
	var parts []string
	for _, pattern := range reasoningTags().inline {
		for _, m := range pattern.FindAllStringSubmatch(text, -1) {
			if part := strings.TrimSpace(m[1]); part != "" && !slices.Contains(parts, part) {
				parts = append(parts, part)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// Scrubber strips reasoning blocks from streamed text deltas while preserving tag-mentions mid-line.
// Opening tags are only matched at the start of a line.
type Scrubber struct {
	inBlock bool
	held    []rune
	newline bool
	hidden  string
}

func NewScrubber() *Scrubber {
	return &Scrubber{newline: true}
}

// Hidden returns the reasoning text stripped during the most recent Feed call.
func (s *Scrubber) Hidden() string {
	return s.hidden
}

// Feed processes one streamed delta and returns visible text, buffering partial tag prefixes.
func (s *Scrubber) Feed(text string) string {
	s.hidden = ""
	if text == "" {
		return ""
	}
	tags := reasoningTags()
	buf := append(s.held, []rune(text)...)
	s.held = nil
	var out, hidden []string
	for len(buf) > 0 {
		if s.inBlock {
			at, size := firstTag(buf, tags.close)
			if at < 0 {
				hidden = append(hidden, string(s.hold(buf, tags.close)))
				break
			}
			hidden = append(hidden, string(buf[:at]))
			buf = buf[at+size:]
			s.inBlock = false
			continue
		}
		start, end, paired := closedPair(buf)
		open, size := s.openAtBoundary(buf, out)
		if paired && (open < 0 || start <= open) {
			s.emit(&out, buf[:start])
			inner := index(buf, []rune{'>'}, start) + 1
			innerEnd := lastIndex(buf, '<', start, end)
			hidden = append(hidden, string(buf[inner:innerEnd]))
			buf = buf[end:]
			continue
		}
		if open >= 0 {
			s.emit(&out, buf[:open])
			s.inBlock = true
			buf = buf[open+size:]
			continue
		}
		s.emit(&out, s.hold(buf, tags.all))
		break
	}
	s.hidden = strings.Join(hidden, "")
	return strings.Join(out, "")
}

// Flush releases buffered non-block prose at stream end and discards any unclosed reasoning block.
func (s *Scrubber) Flush() string {
	tail := ""
	if !s.inBlock {
		tail = string(s.held)
	}
	s.held, s.inBlock, s.newline = nil, false, true
	return stripOrphans(tail)
}

func (s *Scrubber) emit(out *[]string, text []rune) {
	if t := stripOrphans(string(text)); t != "" {
		*out = append(*out, t)
		s.newline = strings.HasSuffix(t, "\n")
	}
}

// hold buffers a trailing partial tag prefix and returns the preceding runes.
func (s *Scrubber) hold(buf []rune, tags [][]rune) []rune {
	n := partialSuffix(buf, tags)
	if n == 0 {
		return buf
	}
	s.held = slices.Clone(buf[len(buf)-n:])
	return buf[:len(buf)-n]
}

// openAtBoundary returns the earliest opening reasoning tag at a line start, or (-1, 0).
func (s *Scrubber) openAtBoundary(buf []rune, emitted []string) (int, int) {
	lower := lowered(buf)
	best, size := -1, 0
	for _, tag := range reasoningTags().open {
		at := index(lower, tag, 0)
		for at >= 0 && !s.boundary(buf, at, emitted) {
			at = index(lower, tag, at+1)
		}
		if at >= 0 && (best < 0 || at < best || at == best && len(tag) < size) {
			best, size = at, len(tag)
		}
	}
	return best, size
}

func (s *Scrubber) boundary(buf []rune, at int, emitted []string) bool {
	newline := s.newline
	if len(emitted) > 0 {
		newline = strings.HasSuffix(emitted[len(emitted)-1], "\n")
	}
	if at == 0 {
		return newline
	}
	before := buf[:at]
	nl := lastIndex(before, '\n', 0, len(before))
	return (newline || nl >= 0) && strings.TrimSpace(string(before[nl+1:])) == ""
}

func stripOrphans(text string) string {
	if !strings.Contains(text, "</") {
		return text
	}
	return reasoningTags().orphanClose.ReplaceAllString(text, "")
}

func lowered(r []rune) []rune {
	out := make([]rune, len(r))
	for i, c := range r {
		out[i] = unicode.ToLower(c)
	}
	return out
}

func index(hay, needle []rune, from int) int {
	for i := max(from, 0); i+len(needle) <= len(hay); i++ {
		if slices.Equal(hay[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

func lastIndex(hay []rune, c rune, from, to int) int {
	for i := to - 1; i >= from; i-- {
		if hay[i] == c {
			return i
		}
	}
	return -1
}

// firstTag returns the index and rune length of the earliest matching tag in buf, case-insensitively.
func firstTag(buf []rune, tags [][]rune) (int, int) {
	lower := lowered(buf)
	best, size := -1, 0
	for _, tag := range tags {
		if at := index(lower, tag, 0); at >= 0 && (best < 0 || at < best || at == best && len(tag) < size) {
			best, size = at, len(tag)
		}
	}
	return best, size
}

// closedPair returns the start and end rune indices of the earliest complete reasoning tag pair in buf.
func closedPair(buf []rune) (int, int, bool) {
	tags := reasoningTags()
	lower := lowered(buf)
	start, end, found := 0, 0, false
	for i := range tags.open {
		open := index(lower, tags.open[i], 0)
		if open < 0 {
			continue
		}
		closing := index(lower, tags.close[i], open+len(tags.open[i]))
		if closing < 0 {
			continue
		}
		if e := closing + len(tags.close[i]); !found || open < start || open == start && e < end {
			start, end, found = open, e, true
		}
	}
	return start, end, found
}

// partialSuffix returns the longest trailing suffix length in buf that is a strict prefix of any tag in tags.
func partialSuffix(buf []rune, tags [][]rune) int {
	lower := lowered(buf)
	for n := min(reasoningTags().longest-1, len(lower)); n > 0; n-- {
		suffix := lower[len(lower)-n:]
		for _, tag := range tags {
			if len(tag) > n && slices.Equal(tag[:n], suffix) {
				return n
			}
		}
	}
	return 0
}
