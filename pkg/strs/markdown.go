package strs

import (
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// unmark is one markdown stripping step: a pattern and its replacement.
type unmark struct {
	pattern *regexp.Regexp
	with    string
}

// unmarking strips markdown formatting (rules, headings, fences, code spans, links, images, emphasis, strikethrough, and extra blank lines)
// while preserving quote, list, and checkbox structure. The steps are compiled on first use.
var unmarking = sync.OnceValue(func() []unmark {
	return []unmark{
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
})

// Unmarked strips markdown syntax while preserving text and line structure. Two passes handle adjacent emphasis spans that share a boundary.
func Unmarked(markdown string) string {
	steps := unmarking()
	for range 2 {
		for _, step := range steps {
			markdown = step.pattern.ReplaceAllString(markdown, step.with)
		}
	}
	return markdown
}

// Settled returns the byte offset >= from where the last mutable markdown block begins, so everything before it can print unchanged.
// It tracks the last paragraph or heading start after a blank line outside fenced code and raw HTML, returning from if none exists.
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

// opensBlock reports whether a column-0 line starts a paragraph or heading (not a list, quote, table, HTML, fence, rule, or reference), returning false if incomplete.
func opensBlock(line string, whole bool) bool {
	r, size := utf8.DecodeRuneInString(line)
	switch {
	case line == "" || r == utf8.RuneError && size <= 1:
		return false
	case r == '#':
		return strings.TrimLeft(line, "#") != "" || whole
	case r == '-' || r == '*' || r == '+' || r == '_':
		// A list item starts with a marker and whitespace, and a thematic break contains only markers.
		rest := line[1:]
		return rest != "" && rest[0] != ' ' && rest[0] != '\t' && strings.Trim(line, string(r)+" \t") != ""
	case r == '`' || r == '~':
		// Three or more markers open fenced code, while fewer start inline code or strikethrough.
		marks := len(line) - len(strings.TrimLeft(line, string(r)))
		return marks < 3 && marks < len(line)
	case r >= '0' && r <= '9':
		// Digits followed by a dot or parenthesis and whitespace start an ordered list item.
		digits := len(line) - len(strings.TrimLeft(line, "0123456789"))
		rest := line[digits:]
		if rest == "" || digits <= 9 && (rest[0] == '.' || rest[0] == ')') && (len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t') {
			return false
		}
		return true
	}
	return !strings.ContainsRune(" \t>|<[:", r)
}

// fenceOf returns the opening fence markers on line, or "" if the line does not open a code fence.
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

// closesFence reports whether line closes a code fence opened with marks.
func closesFence(line, marks string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	run := len(trimmed) - len(strings.TrimLeft(trimmed, marks[:1]))
	return run >= len(marks) && strings.TrimSpace(trimmed[run:]) == ""
}

// rawEnd returns the lowercase closing delimiter for an unclosed raw HTML block opened on line, or "" if none.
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
