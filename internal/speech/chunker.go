package speech

import (
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/transport"
)

var (
	// sentenceEnd matches sentence-ending punctuation followed by whitespace.
	sentenceEnd = pattern(`(?<=[.!?]["'\u2019\u201d)\]]*)\s+`)
	// boundary detects raw text spans that may complete a sentence.
	boundary = pattern("[.!?][\"'\u2019\u201d)\\]*_~`]*\\s|\n")
)

func thinkNames() string {
	names := make([]string, len(transport.ThinkTags))
	for i, name := range transport.ThinkTags {
		names[i] = regexp2.Escape(name)
	}
	return strings.Join(names, "|")
}

// Chunker extracts complete spoken sentences from streamed text deltas.
// It cleans the accumulated prefix up to the last whitespace via Spoken so streamed output matches Spoken on the full reply.
type Chunker struct {
	Least int
	raw   string
	// Byte offset of the last cleaned prefix and start of its final word for boundary checks.
	cleaned, from int
	// Clean spoken text emitted so far.
	said string
}

func NewChunker(least int) *Chunker { return &Chunker{Least: max(1, least)} }

// Feed appends delta and returns any newly completed spoken sentences.
func (c *Chunker) Feed(delta string) []string {
	c.raw += delta
	end := strings.LastIndexAny(c.raw, " \t\n") + 1
	if end <= c.cleaned || !matches(boundary(), c.raw[c.from:end]) {
		return nil
	}
	c.cleaned = end
	c.from = strings.LastIndexAny(strings.TrimRight(c.raw[:end], " \t\n"), " \t\n") + 1
	return c.sentences(c.rest(Spoken(c.raw[:end])))
}

// Spill flushes buffered speech (excluding the final word) when more than over characters are pending.
func (c *Chunker) Spill(over int) []string {
	end := strings.LastIndexAny(c.raw, " \t\n") + 1
	rest := c.rest(Spoken(c.raw[:end]))
	if utf8.RuneCountInString(strings.TrimSpace(rest)) <= over {
		return nil
	}
	cut := strings.LastIndexAny(strings.TrimRight(rest, " \t\n"), " \t\n")
	if cut <= 0 {
		return nil
	}
	c.said += rest[:cut]
	if piece := strings.TrimSpace(rest[:cut]); piece != "" {
		return []string{piece}
	}
	return nil
}

// Flush cleans and returns any remaining buffered speech.
func (c *Chunker) Flush() []string {
	rest := c.rest(Spoken(c.raw))
	c.raw, c.cleaned, c.from, c.said = "", 0, 0, ""
	if piece := strings.TrimSpace(rest); piece != "" {
		return []string{piece}
	}
	return nil
}

// rest returns the unemitted suffix of clean beyond c.said.
func (c *Chunker) rest(clean string) string {
	if rest, ok := strings.CutPrefix(clean, c.said); ok {
		return rest
	}
	runes, said := []rune(clean), utf8.RuneCountInString(c.said)
	if said >= len(runes) {
		return ""
	}
	c.said = string(runes[:said])
	return string(runes[said:])
}

// sentences splits rest into completed sentences of at least c.Least characters, leaving any trailing fragment buffered.
func (c *Chunker) sentences(rest string) []string {
	var out []string
	runes := []rune(rest)
	last := 0
	ends := sentenceEnd()
	m, _ := ends.FindRunesMatch(runes)
	for ; m != nil; m, _ = ends.FindNextMatch(m) {
		end := m.RuneIndex + m.RuneLength
		piece := strings.TrimSpace(string(runes[last:end]))
		if utf8.RuneCountInString(piece) < c.Least {
			continue
		}
		out = append(out, piece)
		last = end
	}
	c.said += string(runes[:last])
	return out
}
