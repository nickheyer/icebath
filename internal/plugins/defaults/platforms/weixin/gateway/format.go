package gateway

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Characters past which a line is broken, as WeChat copies a long line poorly
const lineWidth = 120

// Lines of Markdown that open or close a block of code, lead a heading, divide the rows of a table, are bold alone, start a numbered
// item, or are of small type, after -#
var (
	fenced    = regexp.MustCompile("^```[^`]*$")
	heading   = regexp.MustCompile(`^#{1,6}\s+\S`)
	tableRule = regexp.MustCompile(`^\s*\|?(?:\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?\s*$`)
	boldLine  = regexp.MustCompile(`^\*\*[^*]+\*\*$`)
	numbered  = regexp.MustCompile(`^\d+\.\s`)
	small     = regexp.MustCompile(`^-#(?:\s+(.*))?$`)
)

// A line of Markdown, whether it is a fence, and whether a block of code was open before it
type line struct {
	text         string
	fence, coded bool
}

// The lines of the Markdown, each without the spaces at its end, and where the blocks of code are
func lines(markdown string) []line {
	var out []line
	coded := false
	for _, text := range strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n") {
		text = strings.TrimRightFunc(text, unicode.IsSpace)
		fence := fenced.MatchString(strings.TrimSpace(text))
		out = append(out, line{text: text, fence: fence, coded: coded})
		if fence {
			coded = !coded
		}
	}
	return out
}

// render rewrites the Markdown for WeChat: each run of blank lines becomes a single blank line, a small type line becomes a plain line
// because WeChat has no small type, and a long line outside code and tables is broken at its spaces because WeChat copies long lines
// poorly.
func render(markdown string) string {
	var out []string
	blank := 0
	for _, l := range lines(markdown) {
		if found := small.FindStringSubmatch(l.text); found != nil && !l.fence && !l.coded {
			l.text = found[1]
		}
		if !l.fence && !l.coded && strings.TrimSpace(l.text) == "" {
			if blank++; blank == 1 {
				out = append(out, "")
			}
			continue
		}
		if l.fence || !l.coded {
			blank = 0
		}
		trimmed := strings.TrimSpace(l.text)
		short := l.fence || l.coded || utf8.RuneCountInString(l.text) <= lineWidth
		if short || strings.HasPrefix(trimmed, "|") || tableRule.MatchString(trimmed) {
			out = append(out, l.text)
			continue
		}
		out = append(out, wrap(l.text)...)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// A long line broken at its spaces into lines of at most lineWidth characters, the indent of the line kept on the first and a word
// longer than that whole on a line of its own
func wrap(text string) []string {
	current := text[:len(text)-len(strings.TrimLeftFunc(text, unicode.IsSpace))]
	var out []string
	for _, word := range strings.Fields(text) {
		switch {
		case strings.TrimSpace(current) == "":
			current += word
		case utf8.RuneCountInString(current)+1+utf8.RuneCountInString(word) <= lineWidth:
			current += " " + word
		default:
			out = append(out, current)
			current = word
		}
	}
	return append(out, current)
}

// The paragraphs and the blocks of code of the Markdown, a fence starting or ending a block of its own
func paragraphs(markdown string) []string {
	var out, current []string
	flush := func() {
		if block := strings.TrimSpace(strings.Join(current, "\n")); block != "" {
			out = append(out, block)
		}
		current = nil
	}
	for _, l := range lines(markdown) {
		if l.fence && !l.coded {
			flush()
		}
		if l.fence || l.coded || strings.TrimSpace(l.text) != "" {
			current = append(current, l.text)
		} else {
			flush()
		}
		if l.fence && l.coded {
			flush()
		}
	}
	flush()
	return out
}

// The messages a part of a reply goes out as. Each line goes apart where the settings ask for it, and so do the lines of a short reply
// of a few chatty lines, as people write on a phone. Anything else goes as one message. A line indented under another stays with it,
// and a block of code stays whole
func units(text string, apart bool) []string {
	if !(apart && strings.Contains(text, "\n")) && !chatty(text) {
		return []string{text}
	}
	var out []string
	for _, block := range paragraphs(text) {
		said := strings.Split(block, "\n")
		if fenced.MatchString(strings.TrimSpace(said[0])) {
			out = append(out, block)
			continue
		}
		var current []string
		flush := func() {
			if unit := strings.TrimSpace(strings.Join(current, "\n")); unit != "" {
				out = append(out, unit)
			}
			current = nil
		}
		for _, raw := range said {
			bare := strings.TrimRightFunc(raw, unicode.IsSpace)
			if len(current) > 0 && strings.TrimSpace(bare) != "" && (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) {
				current = append(current, bare)
				continue
			}
			flush()
			if strings.TrimSpace(bare) != "" {
				current = []string{bare}
			}
		}
		flush()
	}
	if len(out) == 0 {
		return []string{text}
	}
	return out
}

// Whether the text is a short reply of two to six chatty lines: the first neither a heading nor a short line that leads into the rest,
// and every line one of chat
func chatty(text string) bool {
	var said []string
	for _, each := range strings.Split(text, "\n") {
		if strings.TrimSpace(each) != "" {
			said = append(said, each)
		}
	}
	if len(said) < 2 || len(said) > 6 {
		return false
	}
	first := strings.TrimSpace(said[0])
	if heading.MatchString(first) || utf8.RuneCountInString(first) <= 24 && (strings.HasSuffix(first, ":") || strings.HasSuffix(first, "：")) {
		return false
	}
	for _, each := range said {
		if !casual(each) {
			return false
		}
	}
	return true
}

// Whether a line reads as a short line of chat rather than an item of a list, a quote, a heading or a row of a table
func casual(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > 48 || strings.HasPrefix(text, " ") || strings.HasPrefix(text, "\t") {
		return false
	}
	for _, mark := range []string{">", "-", "*", "【", "#", "|"} {
		if strings.HasPrefix(trimmed, mark) {
			return false
		}
	}
	return !tableRule.MatchString(trimmed) && !boldLine.MatchString(trimmed) && !numbered.MatchString(trimmed)
}
