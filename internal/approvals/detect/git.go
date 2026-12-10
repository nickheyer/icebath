package detect

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Global git options that take a separate value argument (also matched as --opt=value).
var gitValueOptions = []string{"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--super-prefix", "--config-env",
	"--attr-source"}

const (
	// Maximum $(...) nesting depth supported inside a git option value (e.g., -C $(realpath $(pwd))).
	gitSubstDepth = 4
	// Maximum option words ending in "git" consumed in one search. Additional inner "git" tokens start independent linear searches.
	gitTailWords = 2
	// Global git options without a value argument.
	gitNoValue = `(?:--no-pager|--paginate|--bare|--no-replace-objects|--no-lazy-fetch|--no-optional-locks|--no-advice` +
		`|--(?:literal|glob|noglob|icase)-pathspecs|--(?:html|man|info)-path|--version|--help|-[pPvh])`
	// Prefix before a git push flag, allowing an opening quote stripped by the shell.
	gitPushArgStart = `\s["']?`
)

// Possessive patterns for git global options so option chains stay linear even on non-matching commands.
var (
	// Balanced parentheses for $(...) nested up to gitSubstDepth levels.
	gitParens = nestedParens(gitSubstDepth)
	// Single shell word: quoted spans, $(...), backticks, or unquoted non-separator characters.
	gitAnyWord = `(?:"[^"]*"|'[^']*'|\$` + gitParens + "|`[^`\\n]*`|" + `[^\s;|&"'])++`
	// Shell word not ending in the word "git".
	gitWord = gitAnyWord + `(?<!\bgit)`
	// Single git global option token not ending in "git".
	gitOption = gitOptionPattern(gitWord)
	// git invocation and global options up to the whitespace before the subcommand.
	gitPrefix = gitWithTail(gitTailWords)
	// git push after global options.
	gitPush = gitPrefix + `push\b`
	// Anchored git push for command-position rules, allowing deeper chains of options ending in "git".
	gitAnchored = gitWithTail(32) + `push\b`
	// Stop condition preventing gitPushArgs from crossing into a nested git push invocation.
	gitPushStop = `\bgit(?>` + gitOption + `)*\s+push\b`
	// Arguments within a single git push segment, respecting quotes, escapes, and redirections while stopping at a nested push.
	gitPushArgs = `(?:(?>'[^']*'|"(?:[^"\\]|\\[\s\S])*")|'(?![^']*')|"(?![^"]*")|\\[\s\S]|(?!` + gitPushStop + `)[^;&|\n'"\\]` +
		`|(?<=[<>])&|(?<![<>])&(?=>)|(?<=>)\|)*`
)

// nestedParens builds a possessive regex matching balanced parentheses up to depth levels deep.
func nestedParens(depth int) string {
	parens := `\([^()\n]*\)`
	for range depth - 1 {
		parens = `\((?>[^()\n]|` + parens + `)*+\)`
	}
	return parens
}

// gitOptionPattern builds a pattern matching one global git option and its value (if any).
// Listed value options always consume the next word. Unknown options consume the next word only when it is not a flag or gated verb and another option follows.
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

// gitWithTail matches git followed by global options, allowing up to tail option values ending in "git".
func gitWithTail(tail int) string {
	return `\bgit(?>` + gitOption + `)*(?:(?>` + gitOptionPattern(gitAnyWord) + `)(?<=\bgit)(?>` + gitOption + `)*){0,` +
		strconv.Itoa(tail) + `}\s+`
}

// Spans within which escaped characters can appear (single-quoted, double-quoted, or bare).
var escapeSpans = regexp.MustCompile(`'[^']*'|"(?:[^"\\]|\\[\s\S])*"|\\[\s\S]`)

// joinEscapedWordChars replaces escaped separators, whitespace, and quotes with underscores so words stay intact after backslash stripping.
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
