package render

import "regexp"

// unmarking has the steps that take markdown markup out of a text, in turn, the way alpha's plain text does, and keep the structure of
// quotes, lists and checkboxes: rules, heading and code fence marks, code spans, images and links down to their text, emphasis, strikes,
// and runs of blank lines down to one. An underscore marks emphasis only outside a word, so names such as snake_case stay complete.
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

// Unmarked returns the markdown's text without its markup, with the words and the lines kept. Emphasis next to emphasis comes out on a
// second pass, because one pass leaves the second of two marks that share the space between them.
func Unmarked(markdown string) string {
	for range 2 {
		for _, step := range unmarking {
			markdown = step.pattern.ReplaceAllString(markdown, step.with)
		}
	}
	return markdown
}

// Settled returns the offset where the text's block that later text can still change starts, so everything before it can print
// unchanged: the start of the last paragraph or heading after a blank line, outside fenced code and raw HTML. It returns 0 while no block
// is closed yet.
func Settled(text string) int {
	return settled(text, 0)
}
