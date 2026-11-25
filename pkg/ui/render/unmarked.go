package render

import "regexp"

// Marks of markdown taken out of a text, each step in turn as alpha's plain text takes them, the structure that quotes, lists and checkboxes
// carry kept: rules, the marks of headings and code fences, code spans, images and links to their text, emphasis, strikes, and runs of
// blank lines to one. An underscore marks emphasis only outside a word, so names such as snake_case stay whole
var unmarking = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`(?m)^\s{0,3}(?:[-_]\s*){3,}$`), ""},
	{regexp.MustCompile(`(?m)^\s{0,3}(?:\*\s*){3}\s*$`), ""},
	{regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s+`), ""},
	{regexp.MustCompile("(```+|~~~+)"), ""},
	{regexp.MustCompile("`([^`]*)`"), "$1"},
	{regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`), "$1"},
	{regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`), "$1"},
	{regexp.MustCompile(`\*\*\*([^*]+)\*\*\*`), "$1"},
	{regexp.MustCompile(`(^|\W)___([^_]+)___(\W|$)`), "$1$2$3"},
	{regexp.MustCompile(`\*\*([^*]+)\*\*`), "$1"},
	{regexp.MustCompile(`(^|\W)__([^_]+)__(\W|$)`), "$1$2$3"},
	{regexp.MustCompile(`\*([^\s*][^*]*?[^\s*])\*`), "$1"},
	{regexp.MustCompile(`(^|\W)_([^_\n]+)_(\W|$)`), "$1$2$3"},
	{regexp.MustCompile(`~~([^~]+)~~`), "$1"},
	{regexp.MustCompile(`\n{3,}`), "\n\n"},
}

// The text of markdown with its marks taken out, the words and the lines kept. Emphasis that touches emphasis is taken out on a second
// pass, as one pass leaves the second of two marks that share the space between them
func Unmarked(markdown string) string {
	for range 2 {
		for _, step := range unmarking {
			markdown = step.pattern.ReplaceAllString(markdown, step.with)
		}
	}
	return markdown
}

// Offset in the text where the block that later text can still change starts, so everything before it may be printed as it stands: the
// start of the last paragraph or heading after a blank line, outside fenced code and raw HTML; 0 while no block is closed yet
func Settled(text string) int {
	return settled(text, 0)
}
