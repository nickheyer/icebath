package fsx

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// fenced matches Markdown code fences and inline code spans so embedded paths are ignored.
var fenced = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("(?s)```[^\\n]*\\n.*?```|`[^`\\n]+`") })

// Mentioned returns unique absolute paths mentioned outside code blocks in words matching any extension in endings.
// Leading "~" prefixes are expanded and paths are cleaned; returns nil if endings is empty.
func Mentioned(words string, endings ...string) []string {
	var out []string
	for _, mention := range Mentions(words, endings...) {
		if !slices.Contains(out, mention.Path) {
			out = append(out, mention.Path)
		}
	}
	return out
}

// Mention describes a filesystem path occurrence matched by Mentions.
type Mention struct {
	// Path is the cleaned, tilde-expanded path; Named is the raw substring from words[Start:End].
	Path, Named string
	Start, End  int
}

// Mentions returns all absolute path occurrences outside code blocks in words matching any extension in endings, in order.
func Mentions(words string, endings ...string) []Mention {
	if len(endings) == 0 {
		return nil
	}
	quoted := make([]string, len(endings))
	for i, ending := range endings {
		quoted[i] = regexp.QuoteMeta(ending)
	}
	named := regexp.MustCompile(`(?i)(?:~/|/|[A-Za-z]:[/\\])(?:[\w.\-]+[/\\])*[\w.\-]+\.(?:` + strings.Join(quoted, "|") + `)\b`)
	spans := fenced().FindAllStringIndex(words, -1)
	var out []Mention
	for _, at := range named.FindAllStringIndex(words, -1) {
		if before, _ := utf8.DecodeLastRuneInString(words[:at[0]]); at[0] > 0 && (before == '/' || before == ':' || before == '.' ||
			before == '_' || unicode.IsLetter(before) || unicode.IsDigit(before)) {
			continue
		}
		if slices.ContainsFunc(spans, func(span []int) bool { return span[0] <= at[0] && at[0] < span[1] }) {
			continue
		}
		path := filepath.Clean(ExpandHome(words[at[0]:at[1]]))
		if filepath.IsAbs(path) {
			out = append(out, Mention{Path: path, Named: words[at[0]:at[1]], Start: at[0], End: at[1]})
		}
	}
	return out
}
