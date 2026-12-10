package contexts

import "strings"

const (
	// Tags of the tool call markup a model's raw output can carry, in lower case: they match in any case
	callOpen  = "<toolcall>"
	callClose = "</toolcall>"
	// Text a block of that markup reads as
	callShown = "[processing...]"
)

// Text a user reads with each closed block of tool call markup holding no other opening tag replaced by a note, and then a block never
// closed through the end too when it starts a line, its indent kept. Text without the tag comes back unchanged
func Unmarked(text string) string {
	if indexTag(text, callOpen, 0) < 0 {
		return text
	}
	return unmarkOpen(unmarkClosed(text))
}

// The text with each block from an opening tag to the first closing tag after it, with no opening tag between, replaced
func unmarkClosed(text string) string {
	var b strings.Builder
	kept, from, end := 0, 0, -1
	for {
		open := indexTag(text, callOpen, from)
		if open < 0 {
			break
		}
		body := open + len(callOpen)
		// A closing tag found for an earlier opening tag is still the first one after this one when it lies past its body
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

// The text with the first block that starts a line after spaces or tabs and is never closed replaced through the end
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

// Index of the lower case ASCII tag in the text at or after from, letters matched in any case. -1 when it is not there
func indexTag(text, tag string, from int) int {
	for i := max(from, 0); i+len(tag) <= len(text); i++ {
		if hasTag(text[i:], tag) {
			return i
		}
	}
	return -1
}

// Whether the text starts with the lower case ASCII tag, letters matched in any case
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
