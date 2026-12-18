package gateway

import (
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Line width limit before wrapping, since WeChat renders and copies long lines poorly.
const lineWidth = 120

// Markdown line patterns for code fences, headings, table rules, numbered items, and -# subtext.
var (
	fenced    = lazyRegexp("^```[^`]*$")
	heading   = lazyRegexp(`^#{1,6}\s+\S`)
	tableRule = lazyRegexp(`^\s*\|?(?:\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?\s*$`)
	numbered  = lazyRegexp(`^\d+\.\s`)
	small     = lazyRegexp(`^-#(?:\s+(.*))?$`)
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// line tracks a Markdown line, whether it is a code fence, and whether it sits inside an open code block.
type line struct {
	text         string
	fence, coded bool
}

// lines splits Markdown into lines with trailing whitespace removed and tracks code-block state.
func lines(markdown string) []line {
	var out []line
	coded := false
	fences := fenced()
	for _, text := range strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n") {
		text = strings.TrimRightFunc(text, unicode.IsSpace)
		fence := fences.MatchString(strings.TrimSpace(text))
		out = append(out, line{text: text, fence: fence, coded: coded})
		if fence {
			coded = !coded
		}
	}
	return out
}

// render formats Markdown for WeChat: collapses blank-line runs, strips -# small-text prefixes, and wraps long lines outside code blocks and tables.
func render(markdown string) string {
	var out []string
	blank := 0
	subtext, rule := small(), tableRule()
	for _, l := range lines(markdown) {
		if found := subtext.FindStringSubmatch(l.text); found != nil && !l.fence && !l.coded {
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
		if short || strings.HasPrefix(trimmed, "|") || rule.MatchString(trimmed) {
			out = append(out, l.text)
			continue
		}
		out = append(out, wrap(l.text)...)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// wrap breaks a long line at spaces into chunks up to lineWidth runes, keeping leading indentation on the first line.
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

// paragraphs splits Markdown into paragraph and code-block chunks, isolating each fenced code block.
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

// units splits a reply into separate outgoing messages when apart is true or for short chatty replies, keeping indented lines and code blocks intact.
func units(text string, apart bool) []string {
	if !(apart && strings.Contains(text, "\n")) && !chatty(text) {
		return []string{text}
	}
	var out []string
	fences := fenced()
	for _, block := range paragraphs(text) {
		lines := strings.Split(block, "\n")
		if fences.MatchString(strings.TrimSpace(lines[0])) {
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
		for _, raw := range lines {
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

// chatty reports whether text is a 2-6 line conversational reply suitable for splitting into separate messages.
func chatty(text string) bool {
	var nonEmpty []string
	for _, each := range strings.Split(text, "\n") {
		if strings.TrimSpace(each) != "" {
			nonEmpty = append(nonEmpty, each)
		}
	}
	if len(nonEmpty) < 2 || len(nonEmpty) > 6 {
		return false
	}
	first := strings.TrimSpace(nonEmpty[0])
	if heading().MatchString(first) || utf8.RuneCountInString(first) <= 24 && (strings.HasSuffix(first, ":") || strings.HasSuffix(first, "：")) {
		return false
	}
	for _, each := range nonEmpty {
		if !casual(each) {
			return false
		}
	}
	return true
}

// casual reports whether a line looks like a short chat line rather than a list item, quote, heading, or table row.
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
	return !tableRule().MatchString(trimmed) && !numbered().MatchString(trimmed)
}
