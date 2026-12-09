package detect

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Global options git reads a separate value for, each also spelled --opt=value, which the rules and the self-repo guard step over to
// reach the subcommand
var gitValueOptions = []string{"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--super-prefix", "--config-env",
	"--attr-source"}

const (
	// Deepest $(...) an option's value may nest, as in -C $(realpath $(pwd))
	gitSubstDepth = 4
	// Option words ending in a git word that one search reads. Each such inner git starts a search of its own over the rest of the
	// command, so a search that stops at the next one keeps git -c git -c git ... x linear, and two still cover -C ~/git --git-dir=<repo>/.git
	gitTailWords = 2
	// Options known to take no value
	gitNoValue = `(?:--no-pager|--paginate|--bare|--no-replace-objects|--no-lazy-fetch|--no-optional-locks|--no-advice` +
		`|--(?:literal|glob|noglob|icase)-pathspecs|--(?:html|man|info)-path|--version|--help|-[pPvh])`
	// Start of a push argument, which may open with a quote the shell strips: "-f", '+main', "--force"
	gitPushArgStart = `\s["']?`
)

// The grammar of git's global options before the subcommand (git -C <dir> -c k=v --git-dir=<d> reset --hard), so no option hides a
// destructive subcommand from the rules. A word may hold quoted runs, a backtick run or a $(...), each passed by the shell as one
// argument. Each option is an atomic group with the valued form tried first and every word is possessive: the forms overlap (-c x is also
// two dash-or-word tokens), and a run of option-like tokens would otherwise be split again exponentially on a failed match
var (
	// Parentheses of a $(...) nested up to gitSubstDepth levels, each level an atomic run of characters or one deeper group, so an
	// unclosed $( fails in one pass
	gitParens = nestedParens(gitSubstDepth)
	// One shell word: double or single quoted runs, a $(...), a backtick run, or characters other than blanks, ; | & and quotes
	gitAnyWord = `(?:"[^"]*"|'[^']*'|\$` + gitParens + "|`[^`\\n]*`|" + `[^\s;|&"'])++`
	// A word that does not end in a git word
	gitWord = gitAnyWord + `(?<!\bgit)`
	// One option of a run whose words do not end in a git word
	gitOption = gitOptionPattern(gitWord)
	// git and its global options, then the blank before the subcommand
	gitPrefix = gitWithTail(gitTailWords)
	// A push, past git's global options
	gitPush = gitPrefix + `push\b`
	// A push past git's global options for a rule anchored at a command position, which starts no search at an inner git word and so
	// reads further: git -C a/git -C b/git -C c/git push origin main
	gitAnchored = gitWithTail(32) + `push\b`
	// A push nested in another push's arguments, read without the tail of words ending in git: a tail start inside the push's own
	// arguments (git push x.git --force -o y.git ... push) is no push git would run, and stopping there would hide the force flag
	gitPushStop = `\bgit(?>` + gitOption + `)*\s+push\b`
	// The push's own arguments, bounded to one command segment, so a later command's flag is never the push's: git push -q origin main &&
	// grep -f patterns.txt log is no force push. A quoted string is one atom, so a quoted ; & | does not end the segment and a flag inside
	// quotes is not seen; a lone quote with no partner is one character; an escaped character is one atom; and a redirect's & or |
	// (2>&1, &>, >|) stays inside. Every alternative starts on a different character or lookaround, so a run is read once, and the scan
	// stops at a nested push, whose own search reads the rest
	gitPushArgs = `(?:(?>'[^']*'|"(?:[^"\\]|\\[\s\S])*")|'(?![^']*')|"(?![^"]*")|\\[\s\S]|(?!` + gitPushStop + `)[^;&|\n'"\\]` +
		`|(?<=[<>])&|(?<![<>])&(?=>)|(?<=>)\|)*`
)

// Parentheses of a $(...) that may nest depth levels deep
func nestedParens(depth int) string {
	parens := `\([^()\n]*\)`
	for range depth - 1 {
		parens = `\((?>[^()\n]|` + parens + `)*+\)`
	}
	return parens
}

// One global option and its value, each value read as word. The rules fold case, so -c stands for -C as well. A listed option takes
// the word after it; any other option takes a separate word only when that word is no flag, is not a gated verb followed by a blank,
// and another option follows it, and never when the option is known to take none; anything else dash-led is an option of its own
// (-q, --flag=x, -C/repo, --git-dir=/r/.git) or a lone -
func gitOptionPattern(word string) string {
	var valued []string
	for _, option := range gitValueOptions {
		if option != "-C" {
			valued = append(valued, option)
		}
	}
	return `\s+(?:(?:` + strings.Join(valued, "|") + `)\s+` + word +
		`|(?!` + gitNoValue + `\s)(?:--[^\s=;|&"'` + "`" + `$]++|-[^\s;|&"'` + "`" + `$-])\s+(?!-|(?:push|reset|clean|branch)\s)` + word + `(?=\s+-)` +
		`|-(?:` + word + `|(?=\s)))`
}

// git and its global options, reading at most tail option words that end in a git word, each followed by more ordinary options, then the
// blank before the subcommand
func gitWithTail(tail int) string {
	return `\bgit(?>` + gitOption + `)*(?:(?>` + gitOptionPattern(gitAnyWord) + `)(?<=\bgit)(?>` + gitOption + `)*){0,` +
		strconv.Itoa(tail) + `}\s+`
}

// Spans an escape may sit in: a single quoted run, a double quoted run with its own escapes, or a bare escaped character
var escapeSpans = regexp.MustCompile(`'[^']*'|"(?:[^"\\]|\\[\s\S])*"|\\[\s\S]`)

// Command with each escaped ; & |, blank, tab or quote turned into _, so it stays literal text inside its word once normalization strips
// the backslash: git -C my\ repo push --force keeps my_repo one word. Inside single quotes a backslash is literal, so only the
// separators are joined there. Other escapes, and a backslash before a newline, are kept
func joinEscapedWordChars(command string) string {
	return escapeSpans.ReplaceAllStringFunc(command, func(span string) string {
		joined := ";&| \t\"'`"
		if span[0] == '\'' {
			joined = ";&|"
		}
		var b strings.Builder
		for i := 0; i < len(span); {
			if span[i] != '\\' || i+1 == len(span) || span[i+1] == '\n' {
				b.WriteByte(span[i])
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(span[i+1:])
			if strings.ContainsRune(joined, r) {
				b.WriteByte('_')
			} else {
				b.WriteString(span[i : i+1+size])
			}
			i += 1 + size
		}
		return b.String()
	})
}
