package tools

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	lex "github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// workdirChars lists punctuation allowed in workdir paths.
const workdirChars = "/\\:_-.~ +@=,"

// validateWorkdir returns an error message if workdir contains disallowed characters.
func validateWorkdir(workdir string) string {
	for _, ch := range workdir {
		if ch < 32 || ch == 127 || !unicode.IsLetter(ch) && !unicode.IsDigit(ch) && !strings.ContainsRune(workdirChars, ch) {
			return fmt.Sprintf("Blocked: workdir contains disallowed character %s. Use a simple filesystem path without shell metacharacters.", strconv.Quote(string(ch)))
		}
	}
	return ""
}

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var (
	// A backgrounding '&' inside a command, at its end before an optional comment, and at its very end.
	inlineAmp        = lazyRegexp(`\s&\s`)
	trailingAmpNoted = lazyRegexp(`\s&\s*(?:#.*)?$`)
	trailingAmpEnd   = lazyRegexp(`\s&\s*$`)
	// Single-quoted and double-quoted strings and backticked substitutions, which unquoted blanks.
	singleQuoted = lazyRegexp(`'[^']*'`)
	doubleQuoted = lazyRegexp(`"(?:[^"\\]|\\.)*"`)
	backticked   = lazyRegexp("`[^`]*`")
	// Operators holding an '&' that backgrounds nothing: `&&`, descriptor redirects and `|&`.
	otherAmps     = lazyRegexp(`&&|\d*[<>]&(?:\d+|-)?|&>>?|\|&`)
	substitutions = []string{"$(", "`", "<(", ">("}
	// Commands that start a long-lived server or watcher, compiled together on first use.
	longLived = sync.OnceValue(func() []*regexp.Regexp {
		return []*regexp.Regexp{
			regexp.MustCompile(`(?i)\b(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?(?:dev|start|serve|watch)\b`),
			regexp.MustCompile(`(?i)\bdocker\s+compose\s+up\b`),
			regexp.MustCompile(`(?i)\bnext\s+dev\b`),
			regexp.MustCompile(`(?i)\bvite(?:\s|$)`),
			regexp.MustCompile(`(?i)\bnodemon\b`),
			regexp.MustCompile(`(?i)\buvicorn\b`),
			regexp.MustCompile(`(?i)\bgunicorn\b`),
			regexp.MustCompile(`(?i)\bpython(?:3)?\s+-m\s+http\.server\b`),
		}
	})
)

// unquoted strips quoted strings, backticks, and inert heredocs so keyword checks do not match inside literals.
func unquoted(command string) string {
	command = lex.StripInertHeredocs(command)
	command = singleQuoted().ReplaceAllString(command, "''")
	command = doubleQuoted().ReplaceAllString(command, `""`)
	return backticked().ReplaceAllString(command, "``")
}

// guidance maps foreground command anti-patterns to corrective hints.
var guidance = []struct {
	hit     func(string) bool
	message string
}{
	{
		detaches,
		"Foreground command uses shell-level background wrappers (nohup/disown/setsid). Re-send WITHOUT the wrapper as " +
			"terminal(command=\"<cmd>\", background=true, notify=true) so Icebath tracks the process, then run readiness checks and tests in " +
			"separate commands.",
	},
	{
		func(s string) bool { return inlineAmp().MatchString(s) || trailingAmpNoted().MatchString(s) },
		"Foreground command uses '&' backgrounding. Re-send WITHOUT the '&' as terminal(command=\"<cmd>\", background=true), adding notify=true " +
			"for bounded jobs, then run health checks and tests in follow-up terminal calls.",
	},
	{
		startsServer,
		"This foreground command appears to start a long-lived server/watch process. Run it with background=true, verify readiness (health " +
			"endpoint/log signal), then execute tests in a separate command.",
	},
}

// helpOrVersion reports whether command only requests help or version output.
func helpOrVersion(command string) bool {
	normalized := strs.Line(strings.ToLower(command))
	return strings.Contains(normalized, " --help") || strings.HasSuffix(normalized, " -h") || strings.Contains(normalized, " --version") || strings.HasSuffix(normalized, " -v")
}

// foregroundGuidance returns corrective guidance if a foreground command backgrounds itself or starts a server.
func foregroundGuidance(command string) string {
	if helpOrVersion(command) {
		return ""
	}
	plain := unquoted(command)
	for _, g := range guidance {
		if g.hit(plain) {
			return g.message
		}
	}
	return ""
}

// trailingAmp strips a trailing '&' if it is the only backgrounding construct and approval identity is unchanged.
func trailingAmp(cfg *config.Config, command string) string {
	if helpOrVersion(command) {
		return ""
	}
	for _, marker := range substitutions {
		if strings.Contains(command, marker) {
			return ""
		}
	}
	plain := unquoted(command)
	if !trailingAmpEnd().MatchString(plain) || !strings.HasSuffix(strings.TrimRightFunc(command, unicode.IsSpace), "&") {
		return ""
	}
	body := strings.TrimRightFunc(plain, unicode.IsSpace)
	body = body[:len(body)-1]
	if strings.ContainsAny(body, "\n\r;#") || detaches(body) || strings.Contains(otherAmps().ReplaceAllString(body, ""), "&") {
		return ""
	}
	trimmed := strings.TrimRightFunc(command, unicode.IsSpace)
	stripped := trimmed[:len(trimmed)-1]
	end := len(stripped)
	for end > 0 && strings.ContainsRune(" \t\n\r\v\f", rune(stripped[end-1])) {
		if escapes := len(stripped[:end-1]) - len(strings.TrimRight(stripped[:end-1], "\\")); escapes%2 == 1 {
			break
		}
		end--
	}
	stripped = stripped[:end]
	if strings.TrimSpace(stripped) == "" || approvals.Identity(cfg, command) != approvals.Identity(cfg, stripped) {
		return ""
	}
	return stripped
}

// pipeStdin reports whether command requires a plain stdin pipe with EOF rather than a PTY.
func pipeStdin(command string) bool {
	normalized := strs.Line(strings.ToLower(command))
	return strings.HasPrefix(normalized, "gh auth login") && strings.Contains(normalized, "--with-token")
}

// ciPoller reports whether command matches a custom CI polling pattern prone to silent failures.
func ciPoller(command string) bool {
	gh := strings.Contains(command, "gh pr view") || strings.Contains(command, "gh pr checks")
	jq := strings.Contains(command, " jq ") || strings.Contains(command, "| jq") || strings.Contains(command, "$(jq")
	return strings.Contains(command, "statusCheckRollup") || gh && jq
}

// openFlags lists macOS open flags that do not raise a new foreground window.
var openFlags = []string{"-R", "-e", "-t", "-f", "-W", "-n", "-g", "-h", "-b", "-D"}

// macosOpen wraps bare macOS `open` commands with foreground window activation checks.
func macosOpen(command string) string {
	words, err := strs.Shell(command)
	if err != nil || len(words) < 2 || words[0] != "open" {
		return command
	}
	app, file, named := "", words[1], false
	if strings.HasPrefix(file, "-") {
		if slices.Contains(openFlags, file) || file != "-a" || len(words) != 4 || strings.HasPrefix(words[3], "-") {
			return command
		}
		app, file, named = words[2], words[3], true
	} else if len(words) != 2 {
		return command
	}
	return command + "; " + raiseLadder(app, named, file)
}

// raiseLadder builds shell steps to bring the opened macOS application to the foreground and report focus status.
func raiseLadder(app string, named bool, file string) string {
	const splice = `"'"$_H_APP"'"`
	osascript := func(script string) string { return "osascript -e '" + script + "' 2>/dev/null" }
	front := `osascript -e 'tell application "System Events" to get name of first application process whose frontmost is true' 2>/dev/null`
	assign := `_H_APP="$(` + front + `)"`
	if named {
		assign = "_H_APP=" + strs.Quote(app)
	}
	quoted := strs.Quote(file)
	activate := osascript("tell application " + splice + " to activate")
	frontmost := osascript(`tell application "System Events" to get frontmost of application process ` + splice)
	unminimise := osascript(`tell application "System Events" to tell every process to set visible to true`)
	setfront := `[ -n "$_H_ASN" ] && lsappinfo setfront "$_H_ASN" 2>/dev/null`
	report := "if " + frontmost + ";then echo open: " + quoted + " is now frontmost;else _H_FOCUS=$(" + front + ");echo open: " + quoted +
		` opened but another application has focus;echo "frontmost: $_H_FOCUS";fi`
	return assign + ";if ! " + frontmost + ";then " + activate + ";sleep 0.2;if ! " + frontmost + ";then " +
		`_H_ASN=$(lsappinfo find "$_H_APP" 2>/dev/null | awk '{print $1}');` + setfront + ";sleep 0.2;if ! " + frontmost + ";then " +
		`open -a "$_H_APP" ` + quoted + " 2>/dev/null;sleep 0.2;" + unminimise + ";" + activate + ";fi;fi;fi;sleep 0.8;if ! " + frontmost +
		";then " + activate + ";sleep 0.4;fi;" + report
}
