package terminal

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Valid shell variable name.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// VariableName reports whether name is a valid shell identifier.
func VariableName(name string) bool {
	return envName.MatchString(name)
}

// assignment reports whether token is a leading VAR=value assignment.
func assignment(token string) bool {
	name, _, ok := strings.Cut(token, "=")
	return ok && name != "" && envName.MatchString(name)
}

// Matches a single shell word preserving quotes and escapes.
var shellWord = regexp.MustCompile(`(?s)^(?:'[^']*'?|"(?:\\.|[^"])*"?|\\.|[^\s;|&()])*`)

func readToken(command string, start int) (string, int) {
	end := start + shellWord.FindStringIndex(command[start:])[1]
	return command[start:end], end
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

// env flags that take a separate operand vs boolean flags.
var (
	envValueOptions = map[string]bool{"-u": true, "--unset": true, "-C": true, "--chdir": true, "-a": true, "--argv0": true}
	envFlagOptions  = map[string]bool{"-i": true, "--ignore-environment": true, "-0": true, "--null": true, "-v": true, "--debug": true}
)

// RewriteSudo rewrites sudo invocations to read passwords from stdin (-S with an empty prompt) and returns the rewrite count.
func RewriteSudo(command string) (string, int) {
	return rewriteSudo(command, false)
}

// rewriteSudo rewrites literal sudo executable words, preserving their spelling and arguments, following ordinary env options and
// assignments. Each counted sudo gets -S with an empty prompt appended, or with askpass is prefixed with the askpass helper variable and gets the
// option word the askpass prologue sets.
func rewriteSudo(command string, askpass bool) (string, int) {
	var out []string
	count := 0
	inEnv, operand, options := false, false, false
	for _, ev := range scan(command, false) {
		text := command[ev.start:ev.end]
		out = append(out, text)
		if ev.kind == "op" || ev.kind == "ws" && text == "\n" {
			inEnv, operand, options = false, false, false
		}
		if ev.kind != "word" || !(ev.atStart || inEnv) {
			continue
		}
		words, err := strs.Shell(text)
		if err != nil || len(words) != 1 || strings.ContainsAny(text, "$`*?[]~<>{}") {
			inEnv = false
			continue
		}
		word := words[0]
		if inEnv {
			switch {
			case operand:
				operand = false
				continue
			case options && (word == "-" || word == "--"):
				options = false
				continue
			case options && envValueOptions[word]:
				operand = true
				continue
			case options && (envFlagOptions[word] || longValueOption(word) || shortAttached(word)):
				continue
			case options && strings.HasPrefix(word, "-"):
				inEnv = false
				continue
			case assignment(word):
				options = false
				continue
			}
		} else if assignment(text) {
			continue
		}
		executable := word[strings.LastIndex(word, "/")+1:]
		inEnv, options = executable == "env", executable == "env"
		if executable == "sudo" {
			if askpass {
				out[len(out)-1] = askpassPrefix + out[len(out)-1] + askpassSuffix
			} else {
				out[len(out)-1] += " -S -p ''"
			}
			count++
		}
	}
	return strings.Join(out, ""), count
}

func longValueOption(word string) bool {
	for option := range envValueOptions {
		if strings.HasPrefix(option, "--") && strings.HasPrefix(word, option+"=") {
			return true
		}
	}
	return false
}

func shortAttached(word string) bool {
	for _, option := range []string{"-u", "-C", "-a"} {
		if strings.HasPrefix(word, option) && len(word) > 2 {
			return true
		}
	}
	return false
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

var sudoWrong = regexp.MustCompile(`(?im)` + sudoWrongPattern)

// SudoWrongPassword reports whether output indicates sudo rejected the provided password.
func SudoWrongPassword(output string) bool {
	return sudoWrong.MatchString(output)
}

// Raw output watcher for sudo messages so detection works even if a masked password matches words like "sudo" or "sorry".
var sudoWatch = &rawWatch{pattern: sudoDiagnostics(), cues: cased("sudo", "sorry", "authentication")}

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
