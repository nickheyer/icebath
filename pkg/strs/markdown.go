package strs

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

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

// Settled returns the offset, at or after from, where the text's last block that a later line can still change starts, so everything
// before it can print unchanged: the start of the last line after a blank line that opens a paragraph or a heading, outside fenced code and
// raw HTML, because such a line ends every block before it. It returns from, which starts a line outside them, when no line does.
func Settled(text string, from int) int {
	at, fence, raw, blank := from, "", "", false
	for i := from; i < len(text); {
		end := strings.IndexByte(text[i:], '\n')
		whole := end >= 0
		if !whole {
			end = len(text) - i
		}
		line := text[i : i+end]
		switch {
		case fence != "":
			if whole && closesFence(line, fence) {
				fence = ""
			}
		case raw != "":
			if strings.Contains(strings.ToLower(line), raw) {
				raw = ""
			}
		default:
			if blank && opensBlock(line, whole) {
				at = i
			}
			if whole {
				if fence = fenceOf(line); fence == "" {
					raw = rawEnd(line)
				}
			}
		}
		if blank = strings.TrimSpace(line) == ""; !whole {
			break
		}
		i += end + 1
	}
	return at
}

// opensBlock reports whether a line that starts in its first column opens a paragraph or a heading: no list item, quote, table, raw HTML,
// fenced code, rule, reference or definition starts there. It returns false while the line is still too short to tell.
func opensBlock(line string, whole bool) bool {
	r, size := utf8.DecodeRuneInString(line)
	switch {
	case line == "" || r == utf8.RuneError && size <= 1:
		return false
	case r == '#':
		return strings.TrimLeft(line, "#") != "" || whole
	case r == '-' || r == '*' || r == '+' || r == '_':
		// A list item starts with its mark and a space, and a rule has only its marks
		rest := line[1:]
		return rest != "" && rest[0] != ' ' && rest[0] != '\t' && strings.Trim(line, string(r)+" \t") != ""
	case r == '`' || r == '~':
		// Three marks open fenced code. Fewer start code or struck text inside a paragraph
		marks := len(line) - len(strings.TrimLeft(line, string(r)))
		return marks < 3 && marks < len(line)
	case r >= '0' && r <= '9':
		// Digits, then a dot or a bracket and a space, start a numbered list item
		digits := len(line) - len(strings.TrimLeft(line, "0123456789"))
		rest := line[digits:]
		if rest == "" || digits <= 9 && (rest[0] == '.' || rest[0] == ')') && (len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t') {
			return false
		}
		return true
	}
	return !strings.ContainsRune(" \t>|<[:", r)
}

// fenceOf returns the marks that open fenced code on the line, and empty text when the line does not open fenced code.
func fenceOf(line string) string {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || trimmed == "" || trimmed[0] != '`' && trimmed[0] != '~' {
		return ""
	}
	marks := trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
	if len(marks) < 3 || marks[0] == '`' && strings.Contains(trimmed[len(marks):], "`") {
		return ""
	}
	return marks
}

// closesFence reports whether the line closes the fenced code that the marks opened.
func closesFence(line, marks string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	run := len(trimmed) - len(strings.TrimLeft(trimmed, marks[:1]))
	return run >= len(marks) && strings.TrimSpace(trimmed[run:]) == ""
}

// rawEnd returns the lower case text that ends the raw HTML that the line opens and leaves open, which a blank line does not end. It
// returns empty text when the line does not leave such raw HTML open.
func rawEnd(line string) string {
	trimmed := strings.ToLower(strings.TrimLeft(line, " "))
	if len(line)-len(trimmed) > 3 || !strings.HasPrefix(trimmed, "<") {
		return ""
	}
	for _, tag := range []string{"script", "pre", "style", "textarea"} {
		if rest, ok := strings.CutPrefix(trimmed, "<"+tag); ok && (rest == "" || rest[0] == ' ' || rest[0] == '>' || rest[0] == '\t') {
			if end := "</" + tag + ">"; !strings.Contains(rest, end) {
				return end
			}
			return ""
		}
	}
	for _, pair := range [][2]string{{"<!--", "-->"}, {"<?", "?>"}, {"<![cdata[", "]]>"}} {
		if rest, ok := strings.CutPrefix(trimmed, pair[0]); ok {
			if !strings.Contains(rest, pair[1]) {
				return pair[1]
			}
			return ""
		}
	}
	if len(trimmed) > 2 && trimmed[1] == '!' && trimmed[2] >= 'a' && trimmed[2] <= 'z' && !strings.Contains(trimmed, ">") {
		return ">"
	}
	return ""
}
