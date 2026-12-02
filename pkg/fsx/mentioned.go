package fsx

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Blocks and spans of code in words, whose paths name no file for a person
var fenced = regexp.MustCompile("(?s)```[^\\n]*\\n.*?```|`[^`\\n]+`")

// Paths of this computer the words name outside their blocks and spans of code, each once in the order named, cleaned and a leading ~
// written out: whole from the root, the home folder or a drive, the name ending in one of the endings in any case, such as png or tar.gz.
// A path inside a word, an address or another path is none; none for no endings
func Mentioned(words string, endings ...string) []string {
	var out []string
	for _, mention := range Mentions(words, endings...) {
		if !slices.Contains(out, mention.Path) {
			out = append(out, mention.Path)
		}
	}
	return out
}

// One place words name a path of this computer, as Mentions finds it
type Mention struct {
	// The path cleaned with a leading ~ written out, and as the words have it, which is what the words hold from Start up to End
	Path, Named string
	Start, End  int
}

// Every place the words name a path of this computer the way Mentioned finds them, in order, a path named twice found twice
func Mentions(words string, endings ...string) []Mention {
	if len(endings) == 0 {
		return nil
	}
	quoted := make([]string, len(endings))
	for i, ending := range endings {
		quoted[i] = regexp.QuoteMeta(ending)
	}
	named := regexp.MustCompile(`(?i)(?:~/|/|[A-Za-z]:[/\\])(?:[\w.\-]+[/\\])*[\w.\-]+\.(?:` + strings.Join(quoted, "|") + `)\b`)
	spans := fenced.FindAllStringIndex(words, -1)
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
