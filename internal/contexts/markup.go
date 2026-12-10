package contexts

import "strings"

const (
	// Tool-call markup tags matched case-insensitively in raw model output.
	callOpen  = "<toolcall>"
	callClose = "</toolcall>"
	// callShown replaces stripped tool-call markup blocks in user-visible text.
	callShown = "[processing...]"
)

// Unmarked replaces closed <toolcall>...</toolcall> blocks (and unclosed line-leading <toolcall> blocks to EOF) with callShown.
func Unmarked(text string) string {
	if indexTag(text, callOpen, 0) < 0 {
		return text
	}
	return unmarkOpen(unmarkClosed(text))
}

// unmarkClosed replaces each innermost <toolcall>...</toolcall> block with callShown.
func unmarkClosed(text string) string {
	var b strings.Builder
	kept, from, end := 0, 0, -1
	for {
		open := indexTag(text, callOpen, from)
		if open < 0 {
			break
		}
		body := open + len(callOpen)
		// Reuse a previously found closing tag if it lies past this opening tag's body.
		if end < body {
			if end = indexTag(text, callClose, body); end < 0 {
				break
			}
		}
		if next := indexTag(text, callOpen, body); next >= 0 && next < end {
			from = next
			continue
		}
		b.WriteString(text[kept:open])
		b.WriteString(callShown)
		kept = end + len(callClose)
		from = kept
	}
	if kept == 0 {
		return text
	}
	b.WriteString(text[kept:])
	return b.String()
}

// unmarkOpen replaces an unclosed line-leading <toolcall> block through the end of text with callShown.
func unmarkOpen(text string) string {
	last := -1
	for i := len(text) - len(callClose); i >= 0; i-- {
		if hasTag(text[i:], callClose) {
			last = i
			break
		}
	}
	for start := 0; ; {
		at := start
		for at < len(text) && (text[at] == ' ' || text[at] == '\t') {
			at++
		}
		if hasTag(text[at:], callOpen) && last < at+len(callOpen) {
			return text[:at] + callShown
		}
		line := strings.IndexByte(text[start:], '\n')
		if line < 0 {
			return text
		}
		start += line + 1
	}
}

// indexTag finds the first case-insensitive occurrence of lowercase ASCII tag at or after from, or -1.
func indexTag(text, tag string, from int) int {
	for i := max(from, 0); i+len(tag) <= len(text); i++ {
		if hasTag(text[i:], tag) {
			return i
		}
	}
	return -1
}

// hasTag reports whether text starts with lowercase ASCII tag, matching case-insensitively.
func hasTag(text, tag string) bool {
	if len(text) < len(tag) {
		return false
	}
	for i := range len(tag) {
		c := text[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != tag[i] {
			return false
		}
	}
	return true
}
