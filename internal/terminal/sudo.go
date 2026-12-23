package terminal

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Valid shell variable name.
var envName = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// VariableName reports whether name is a valid shell identifier.
func VariableName(name string) bool {
	return envName().MatchString(name)
}

// assignment reports whether token is a leading VAR=value assignment.
func assignment(token string) bool {
	name, _, ok := strings.Cut(token, "=")
	return ok && name != "" && envName().MatchString(name)
}

// Matches a single shell word preserving quotes and escapes.
var shellWord = lazyRegexp(`(?s)^(?:'[^']*'?|"(?:\\.|[^"])*"?|\\.|[^\s;|&()])*`)

func readToken(command string, start int) (string, int) {
	end := start + shellWord().FindStringIndex(command[start:])[1]
	return command[start:end], end
}

// space reports whether b is ASCII whitespace used as a token separator.
func space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// shellEvent represents a token or operator produced by the command line scanner.
type shellEvent struct {
	kind       string
	start, end int
	atStart    bool
}

// scan tokenizes command with quote awareness for RewriteSudo and RewriteCompoundBackground.
func scan(command string, background bool) []shellEvent {
	var events []shellEvent
	atStart := true
	parens, braces := 0, 0
	twoChar := []string{"&&", "||", ";;"}
	if background {
		twoChar = []string{"&&", "||", "&>"}
	}
	for i, n := 0, len(command); i < n; {
		ch := command[i]
		grouped := parens > 0 || braces > 0
		wasStart := atStart
		var kind string
		var end int
		switch {
		case space(ch):
			kind, end = "ws", i+1
			if grouped {
				kind = "skip"
			}
			atStart = atStart || ch == '\n'
		case ch == '#':
			kind, end = "comment", n
			if j := strings.IndexByte(command[i:], '\n'); j >= 0 {
				end = i + j
			}
		case background && ch == '\\' && i+1 < n:
			kind, end = "escape", i+2
		case background && (ch == '\'' || ch == '"'):
			_, end = readToken(command, i)
			kind = "word"
		case background && (ch == '(' || ch == ')' || ch == '{' && i+1 < n && space(command[i+1]) || ch == '}' && braces > 0):
			switch ch {
			case '(':
				parens++
			case ')':
				parens = max(parens-1, 0)
			case '{':
				braces++
			case '}':
				braces--
			}
			kind, end = "op", i+1
		case background && grouped:
			kind, end = "skip", i+1
		case prefixed(command[i:], twoChar):
			kind, end, atStart = "op", i+2, true
		case strings.IndexByte(";|&()", ch) >= 0:
			kind, end = "op", i+1
			atStart = ch != ')'
		default:
			var token string
			token, end = readToken(command, i)
			kind = "word"
			atStart = atStart && assignment(token)
		}
		end = max(end, i+1)
		events = append(events, shellEvent{kind: kind, start: i, end: end, atStart: wasStart})
		i = end
	}
	return events
}

func prefixed(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// RewriteSudo rewrites sudo invocations to read passwords from stdin (-S with an empty prompt) and returns the rewrite count.
func RewriteSudo(command string) (string, int) {
	return rewriteSudo(command, false)
}

// rewriteSudo rewrites literal sudo executable words while preserving spelling and arguments, covering both direct command words after
// assignments and sudo invocations behind env. Counted invocations either append -S with an empty prompt or prefix the askpass variable
// and option word set by the askpass prologue.
func rewriteSudo(command string, askpass bool) (string, int) {
	_, texts, counted := countedSudos(command)
	out := slices.Clone(texts)
	for _, at := range counted {
		if askpass {
			out[at] = askpassPrefix + out[at] + askpassSuffix
		} else {
			out[at] += " -S -p ''"
		}
	}
	return strings.Join(out, ""), len(counted)
}

// countedSudos scans command and returns its events, the text of each, and the index of the event holding each sudo word the rewriter
// counts, in the order they are written.
func countedSudos(command string) (events []shellEvent, texts []string, counted []int) {
	events = scan(command, false)
	texts = make([]string, len(events))
	for i, ev := range events {
		texts[i] = command[ev.start:ev.end]
	}
	for i, ev := range events {
		if ev.kind != "word" || !ev.atStart || assignment(texts[i]) {
			continue
		}
		if at := sudoWord(events, texts, i); at >= 0 {
			counted = append(counted, at)
		}
	}
	return events, texts, counted
}

// sudoWord returns the index of the event holding the sudo word the simple command starting at the word event i runs, or -1: that word
// itself, or the command an env there runs, followed through one env after another. A word the scanner cannot read as written ends the
// search, since it may stand for other words.
func sudoWord(events []shellEvent, texts []string, i int) int {
	for {
		word, ok := literal(texts[i])
		if !ok {
			return -1
		}
		if word[strings.LastIndex(word, "/")+1:] == "sudo" {
			return i
		}
		if name, _ := shell.WrapperName(word); name != "env" {
			return -1
		}
		// The words env is given: those up to the end of its simple command, or up to the first one that cannot be read as written.
		var args []string
		var at []int
		for j := i + 1; j < len(events); j++ {
			if events[j].kind == "op" || events[j].kind == "ws" && texts[j] == "\n" {
				break
			}
			if events[j].kind != "word" {
				continue
			}
			arg, ok := literal(texts[j])
			if !ok {
				break
			}
			args, at = append(args, arg), append(at, j)
		}
		start := envCommand(args)
		if start < 0 {
			return -1
		}
		i = at[start]
	}
}

// envCommand returns the args index for the executable launched by env, or -1 if no executable follows, env uses -S string splitting,
// or options are ambiguous. Option parsing delegates to the approvals reader so rewriting and approval checks stay aligned.
func envCommand(args []string) int {
	at := -1
	for _, run := range shell.Runs("env", args) {
		switch {
		case run.Rejected:
			continue
		case run.Shell || at >= 0 && run.At != at:
			return -1
		}
		at = run.At
	}
	return at
}

// literal returns the word text spells when the shell reads it as that one word wherever it runs, and false for text holding an
// expansion, a glob, a redirection or a brace.
func literal(text string) (string, bool) {
	words, err := strs.Shell(text)
	if err != nil || len(words) != 1 || strings.ContainsAny(text, "$`*?[]~<>{}") {
		return "", false
	}
	return words[0], true
}

// RewriteCompoundBackground wraps `A && B &` as `A && { B & }` so bash does not wait on a subshell for B.
func RewriteCompoundBackground(command string) string {
	chain := -1
	var rewrites [][2]int
	for _, ev := range scan(command, true) {
		text := command[ev.start:ev.end]
		switch {
		case ev.kind == "op" && (text == "&&" || text == "||"):
			chain = ev.end
		case ev.kind == "ws" && text == "\n" || ev.kind == "op" && (text == ";" || text == "|" || text == "}"):
			chain = -1
		case ev.kind == "op" && text == "&":
			j := ev.start - 1
			for j >= 0 && space(command[j]) {
				j--
			}
			if j >= 0 && (command[j] == '<' || command[j] == '>') {
				continue
			}
			if chain >= 0 {
				rewrites = append(rewrites, [2]int{chain, ev.start})
			}
			chain = -1
		}
	}
	result := command
	for k := len(rewrites) - 1; k >= 0; k-- {
		insert, amp := rewrites[k][0], rewrites[k][1]
		for insert < amp && space(result[insert]) {
			insert++
		}
		suffix := result[amp+1:]
		tail := strings.TrimLeft(suffix, " \t")
		separator := ""
		if tail != "" && (strings.IndexByte(";\n&|)}", tail[0]) < 0 || strings.HasPrefix(tail, "&>")) {
			separator = " ;"
		}
		result = result[:insert] + "{ " + result[insert:amp] + "& }" + separator + suffix
	}
	return result
}

// Messages printed by sudo and sudo-rs when a password is required without a TTY.
var sudoHeadless = []string{"sudo: a password is required", "sudo: no tty present", "sudo: a terminal is required",
	"sudo: interactive authentication is required"}

// SudoHeadless reports whether output indicates sudo failed because no password prompt was available.
func SudoHeadless(output string) bool {
	for _, marker := range sudoHeadless {
		if strings.Contains(output, marker) {
			return true
		}
	}
	return false
}

// Matches sudo and sudo-rs wrong-password messages at line start (ignoring timestamped log lines such as auth.log).
const sudoWrongPattern = `^[ \t]*(?:\[sudo[^\]\n]*\][^\n]*?:[ \t]*)?` +
	`(?:sudo(?:-rs)?:[ \t]*(?:(?:maximum[ \t]+)?\p{Nd}+[ \t]+)?(?:incorrect (?:password|authentication) attempts?|authentication failed)` +
	`|(?:sudo(?:-rs)?:[ \t]*)?(?:sorry|authentication failed), try again)`

var sudoWrong = lazyRegexp(`(?im)` + sudoWrongPattern)

// SudoWrongPassword reports whether output indicates sudo rejected the provided password.
func SudoWrongPassword(output string) bool {
	return sudoWrong().MatchString(output)
}

// Raw output watcher for sudo messages so detection works even if a masked password matches words like "sudo" or "sorry".
var sudoWatch = sync.OnceValue(func() *rawWatch {
	return &rawWatch{pattern: sudoDiagnostics(), cues: cased("sudo", "sorry", "authentication")}
})

// sudoDiagnostics builds the combined case-insensitive regex for sudo headless and wrong-password messages.
func sudoDiagnostics() *regexp.Regexp {
	phrases := make([]string, 0, len(sudoHeadless)+1)
	for _, phrase := range sudoHeadless {
		phrases = append(phrases, regexp.QuoteMeta(phrase))
	}
	phrases = append(phrases, "(?:"+sudoWrongPattern+")")
	return regexp.MustCompile(`(?im)` + strings.Join(phrases, "|"))
}

// cased returns lowercase, uppercase, and capitalized forms of each word.
func cased(words ...string) []string {
	var out []string
	for _, word := range words {
		out = append(out, strings.ToLower(word), strings.ToUpper(word), strings.ToUpper(word[:1])+strings.ToLower(word[1:]))
	}
	return out
}
