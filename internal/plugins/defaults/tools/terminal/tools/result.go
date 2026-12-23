package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// result is the JSON payload returned to the model for a terminal call.
type result struct {
	Output         string  `json:"output"`
	ExitCode       *int    `json:"exit_code"`
	Error          *string `json:"error"`
	Status         string  `json:"status,omitempty"`
	UserSummary    string  `json:"user_summary,omitempty"`
	SessionID      string  `json:"session_id,omitempty"`
	Pid            int     `json:"pid,omitempty"`
	Reason         string  `json:"reason,omitempty"`
	RetryHint      string  `json:"retry_hint,omitempty"`
	Cwd            string  `json:"cwd,omitempty"`
	Recreated      string  `json:"environment_recreated,omitempty"`
	CwdFallback    string  `json:"cwd_fallback,omitempty"`
	TotalChars     int     `json:"output_total_chars,omitempty"`
	FullOutput     string  `json:"full_output_path,omitempty" tools:"saved"`
	TruncationNote string  `json:"truncation_note,omitempty"`
	// Verification evidence recorded when the command ran checks on the workspace.
	Evidence          *tools.Evidence `json:"verification_evidence,omitempty"`
	Approval          string          `json:"approval,omitempty"`
	ExitMeaning       string          `json:"exit_code_meaning,omitempty"`
	Hint              string          `json:"hint,omitempty"`
	SudoAuthFailed    bool            `json:"sudo_auth_failed,omitempty"`
	SudoCacheCleared  bool            `json:"sudo_cache_cleared,omitempty"`
	Persist           bool            `json:"persist_on_release,omitempty"`
	PtyNote           string          `json:"pty_note,omitempty"`
	AutoBackgrounded  string          `json:"auto_backgrounded,omitempty"`
	Notify            *bool           `json:"notify_on_complete,omitempty"`
	NotifyUnsupported string          `json:"notify_unsupported,omitempty"`
	WatchIgnored      string          `json:"watch_patterns_ignored,omitempty"`
	HeartbeatSeconds  int             `json:"heartbeat_seconds,omitempty"`
	HeartbeatIgnored  string          `json:"heartbeat_ignored,omitempty"`
	WatchPatterns     []string        `json:"watch_patterns,omitempty"`
	Promoted          string          `json:"promoted_from_foreground,omitempty"`
	Note              string          `json:"note,omitempty"`
}

// defaultOutputLimit is the fallback character cap for command output when no positive limit is configured.
const defaultOutputLimit = 50_000

// outputLimit returns the configured maximum command output length.
func outputLimit(cfg *config.Config) int {
	if limit := cfg.GetInt(toolsconfig.OutputMaxBytes); limit > 0 {
		return limit
	}
	return defaultOutputLimit
}

// recreatedNote warns that the execution sandbox was recreated during the command.
const recreatedNote = "The execution environment was recreated while running this command (the previous container/sandbox was gone). Persistent " +
	"files were restored where the backend supports it, but background processes and any files outside persisted paths from earlier commands " +
	"may be lost, so verify state before relying on prior work."

// finish formats a completed command result, applying hooks, truncation, redaction, and exit diagnostics.
func (r *registrant) finish(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command, cwd, note string,
	res *terminal.Result) string {
	cfg := call.Env.Config
	if req.workdir == "" && res.Cwd != "" {
		lease.Record(res.Cwd)
	}
	output, authFailed, cleared := r.sudoNotes(call, command, res.Output, res.Signals)
	if res.Code != 0 {
		output += holdNote(lease, output)
	}
	// Run transform_terminal_output hooks before truncation.
	code := res.Code
	output = r.hooks.TransformTerminal(ctx, cfg, hooks.TerminalOutput{Command: command, Output: output, ReturnCode: &code,
		Task: cmp.Or(hooks.TurnOf(ctx).Task, call.SessionID), Backend: lease.Backend.Name, ID: call.ToolCallID, DataUse: hooks.TurnOf(ctx).DataUse})
	// Redact after truncation as well as before so partial secret fragments at cut boundaries are masked.
	output = safetext.StripANSI(terminal.Truncate(cfg.Profile(), output, outputLimit(cfg), ""))
	output = terminal.Redact(cfg, strings.TrimSpace(output), command, false)
	meaning := exitMeaning(command, res.Code)
	hint := ""
	if res.Code == 0 {
		hint = maskedSuccess(command, output)
	} else if meaning == "" {
		hint = failureHint(res.Code, output, seconds(cfg, terminalconfig.MaxForeground))
	}
	changed := ""
	if res.Cwd != "" && cwd != "" && fsx.Resolved(res.Cwd) != fsx.Resolved(cwd) {
		changed = res.Cwd
	}
	if note != "" && res.Code == 130 && strings.Contains(output, "[Command interrupted]") {
		note = strings.TrimRight(note, ".") + ", then interrupted."
	}
	out := result{Output: output, ExitCode: &res.Code, Cwd: changed, Approval: note, ExitMeaning: meaning, Hint: hint,
		SudoAuthFailed: authFailed, SudoCacheCleared: cleared}
	out.Evidence = r.tools.Verified(call.Env, tools.Run{Command: command, Cwd: cwd, Session: call.SessionID, Code: res.Code, Output: output,
		Pipeline: res.Pipeline})
	if res.Recreated {
		out.Recreated = recreatedNote
	}
	if res.Fallback != nil {
		out.CwdFallback = fallbackNote(res.Fallback)
	}
	if res.Spilled != "" {
		if err := cleanSpill(cfg, res.Spilled, command); err != nil {
			log.Debug().Err(err).Msg("spill cleanup failed, dropping spill handle")
			os.Remove(res.Spilled)
		} else {
			saved := r.host.Visible(cfg, res.Spilled)
			out.TotalChars, out.FullOutput = res.Total, saved
			out.TruncationNote = fmt.Sprintf("Output exceeded the capture window (head+tail shown). Full output (%s chars) saved to %s. Search it "+
				"with search_files or page it with read_file instead of re-running the command.", strs.Thousands(res.Total), saved)
		}
	}
	return tools.JSON(out)
}

// cleanSpill strips ANSI sequences and redacts secrets in a spilled output file.
func cleanSpill(cfg *config.Config, path, command string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := strings.TrimPrefix(terminal.Decode(raw), "\ufeff")
	return terminal.WriteExclusive(path, terminal.Redact(cfg, safetext.StripANSI(text), command, false), true, true)
}

// promote annotates a background spawn result when a foreground timeout exceeded the cap and was promoted.
func promote(out string, requested, ceiling int) string {
	var res result
	if json.Unmarshal([]byte(out), &res) != nil || res.Error != nil {
		return out
	}
	template := promotedPollOnly
	if res.Notify != nil && *res.Notify {
		template = promotedNote
	}
	res.Promoted = strings.NewReplacer("{requested}", strconv.Itoa(requested), "{cap}", strconv.Itoa(ceiling)).Replace(template)
	return tools.JSON(res)
}

const promotedNote = "Requested foreground timeout {requested}s exceeds the {cap}s cap, so this command was started as a tracked background process " +
	"with notify_on_complete=true instead of being refused. Do NOT re-run it. Its completion (exit code + output tail) arrives as a notification. " +
	"Poll with process_manage(action=\"poll\", session_id=...) if you need it sooner."

const promotedPollOnly = "Requested foreground timeout {requested}s exceeds the {cap}s cap, so this command was started as a tracked background " +
	"process instead of being refused. Do NOT re-run it. This session cannot receive completion notifications, so poll it with " +
	"process_manage(action=\"poll\", session_id=...) until it exits."

// signalNotes describes fatal termination signals by POSIX signal number, "" for a signal without a note.
var signalNotes = [...]string{
	3:  "SIGQUIT (quit from keyboard)",
	4:  "SIGILL (illegal instruction: corrupt binary or wrong architecture)",
	6:  "SIGABRT (abort: assertion failure, fatal runtime error, or glibc abort)",
	7:  "SIGBUS (bus error: misaligned or unmapped memory access)",
	8:  "SIGFPE (fatal arithmetic error, e.g. integer division by zero)",
	9:  "SIGKILL, often the kernel OOM killer on memory exhaustion, or an explicit kill -9",
	11: "SIGSEGV (segmentation fault: the program crashed)",
	13: "SIGPIPE (wrote to a closed pipe, e.g. output piped to a reader that exited)",
	15: "SIGTERM (terminated: kill/timeout or shutdown requested it to stop)",
	24: "SIGXCPU (CPU time limit exceeded)",
	25: "SIGXFSZ (file size limit exceeded)",
}

// signalNote returns the note for fatal termination signal signum, or "" for a signal without a note.
func signalNote(signum int) string {
	if signum < 0 || signum >= len(signalNotes) {
		return ""
	}
	return signalNotes[signum]
}

// signalNames maps Linux POSIX signal numbers to names.
var signalNames = []string{"", "SIGHUP", "SIGINT", "SIGQUIT", "SIGILL", "SIGTRAP", "SIGABRT", "SIGBUS", "SIGFPE", "SIGKILL", "SIGUSR1", "SIGSEGV",
	"SIGUSR2", "SIGPIPE", "SIGALRM", "SIGTERM", "SIGSTKFLT", "SIGCHLD", "SIGCONT", "SIGSTOP", "SIGTSTP", "SIGTTIN", "SIGTTOU", "SIGURG", "SIGXCPU",
	"SIGXFSZ", "SIGVTALRM", "SIGPROF", "SIGWINCH", "SIGIO", "SIGPWR", "SIGSYS"}

// signalExit formats a human-readable explanation if code represents signal termination.
func signalExit(code int) string {
	if code < 0 {
		signum := -code
		if signum == 2 {
			return ""
		}
		if note := signalNote(signum); note != "" {
			return fmt.Sprintf("Command terminated by signal %d: %s", signum, note)
		}
		name := fmt.Sprintf("signal %d", signum)
		if signum < len(signalNames) {
			name = signalNames[signum]
		}
		return fmt.Sprintf("Command terminated by %s (signal %d)", name, signum)
	}
	if note := signalNote(code - 128); code > 128 && note != "" {
		return fmt.Sprintf("Exit code %d usually means the command was terminated by signal %d: %s", code, code-128, note)
	}
	return ""
}

// exitSemantics maps common commands to non-error or informational exit codes, built on first use.
var exitSemantics = sync.OnceValue(func() map[string]map[int]string {
	m := map[string]map[int]string{}
	for _, name := range []string{"grep", "egrep", "fgrep", "rg", "ag", "ack"} {
		m[name] = map[int]string{1: "No matches found (not an error)"}
	}
	for _, name := range []string{"diff", "colordiff"} {
		m[name] = map[int]string{1: "Files differ (expected, not an error)"}
	}
	for _, name := range []string{"test", "["} {
		m[name] = map[int]string{1: "Condition evaluated to false (expected, not an error)"}
	}
	m["find"] = map[int]string{1: "Some directories were inaccessible (partial results may still be valid)"}
	m["curl"] = map[int]string{6: "Could not resolve host", 7: "Failed to connect to host", 22: "HTTP response code indicated error (e.g. 404, 500)", 28: "Operation timed out"}
	m["git"] = map[int]string{1: "Non-zero exit (often normal, e.g. 'git diff' returns 1 when files differ)"}
	return m
})

// segments matches each list or pipe operator between two commands, with the spaces around it.
var segments = lazyRegexp(`\s*(?:\|\||&&|[|;])\s*`)

// exitMeaning explains signal or non-error exit codes for command, returning "" otherwise.
func exitMeaning(command string, code int) string {
	if code == 0 {
		return ""
	}
	if note := signalExit(code); note != "" {
		return note
	}
	parts := segments().Split(command, -1)
	last := parts[len(parts)-1]
	base := ""
	for _, word := range strings.Fields(strings.TrimSpace(last)) {
		if !strings.Contains(word, "=") || strings.HasPrefix(word, "-") {
			base = word[strings.LastIndex(word, "/")+1:]
			break
		}
	}
	return exitSemantics()[base][code]
}

// hintScan caps the output prefix scanned for failure recovery hints.
const hintScan = 4000

// missingHint suggests what to run instead of a command that was not found, with a dedicated suggestion for python or pip invoked without
// a version suffix.
func missingHint(name string) string {
	switch name {
	case "python":
		return "This system has no bare `python`. Use `python3`, or the project venv's interpreter (e.g. .venv/bin/python)."
	case "pip":
		return "This system has no bare `pip`. Use `pip3`, `python3 -m pip`, or the project venv's pip (e.g. .venv/bin/pip)."
	}
	return "`" + name + "` is not installed or not on PATH. Verify with `which " + name + "`, then install it or use an absolute path instead of retrying the same command."
}

// outputHint pairs a regex pattern with a recovery message formatter.
type outputHint struct {
	pattern *regexp.Regexp
	message func(groups []string) string
}

// quoted builds an outputHint that substitutes {0} with the first capture group.
func quoted(pattern, message string) outputHint {
	return outputHint{regexp.MustCompile(pattern), func(groups []string) string {
		if len(groups) > 1 {
			return strings.ReplaceAll(message, "{0}", groups[1])
		}
		return message
	}}
}

// outputHints lists output error patterns in priority order, compiled on first use.
var outputHints = sync.OnceValue(func() []outputHint {
	return []outputHint{
		quoted(`Unknown JSON field: "?(\w+)`, "The installed gh does not support the JSON field '{0}'. The valid field list is printed in the output above, so retry using only fields from that list."),
		quoted(`(?m)^CONFLICT |Automatic merge failed|needs merge`, "Git merge conflict. Do not retry this command. Resolve the conflicted files listed above (edit, then `git add`), then continue (`git rebase --continue` / commit the merge), or abort with `--abort`."),
		{regexp.MustCompile(`(?:bash: line \d+: |bash: |sh: \d*:? ?)?([\w.+-]+): command not found`), func(groups []string) string { return missingHint(groups[1]) }},
		quoted(`(?:ModuleNotFoundError|ImportError): No module named '?([\w.]+)`, "Python cannot import '{0}'. Most often the wrong interpreter is running: activate the project venv (e.g. `source .venv/bin/activate`) or invoke its python directly. Only pip install if the package is genuinely absent from that venv."),
		quoted(`(?:fatal|error):.*?'([^']+)' already exists`, "'{0}' already exists, so retrying unchanged will keep failing. Reuse it, choose another name, or delete it first if it is genuinely stale."),
		quoted(`API rate limit|was submitted too quickly`, "GitHub API rate limit hit, so immediate retries will keep failing. Continue with other work and retry this operation later."),
		quoted(`Permission denied|EACCES`, "Permission denied. Check the target path's ownership/mode (`ls -la`) and prefer a user-writable location. Only escalate to sudo if the task genuinely requires it."),
	}
})

// exitHint returns recovery guidance for special shell exit codes (126, 137, 124).
func exitHint(code, ceiling int) string {
	switch code {
	case 126:
		return "Exit 126: the file was found but is not executable. `chmod +x` it or invoke it via its interpreter (e.g. `bash script.sh`)."
	case 137:
		return "Exit 137: the process was SIGKILLed, usually out-of-memory or an external kill. Reduce memory use or check `dmesg | tail` before retrying."
	case 124:
		return fmt.Sprintf("Exit 124: the command hit its timeout. Raise timeout= (foreground max %ds) or run it with background=true and notify=true.", ceiling)
	}
	return ""
}

// wrapperCd matches bash's error for the wrapper's own `builtin cd -- <cwd> || exit 126`, run before a command that may not fall back
// (an explicit workdir). The shell path may start with a drive letter, and bash localizes "line N: " ("Zeile 2: ", "ligne 2 : ").
var wrapperCd = lazyRegexp(`^(?:[A-Za-z]:)?[^:\n]*: (?:[^:\n]+ \d+ ?: )?cd: (.+): ([^:\n]+)$`)

// wrapperCdHint explains an exit 126 whose last output line is the wrapper's failed cd: the command never ran, and the working directory
// is the problem, so the chmod hint for 126 would send the model after the wrong file.
func wrapperCdHint(output string) string {
	last := strings.TrimRightFunc(strs.Tail(output, hintScan), unicode.IsSpace)
	last = last[strings.LastIndexByte(last, '\n')+1:]
	m := wrapperCd().FindStringSubmatch(last)
	if m == nil {
		return ""
	}
	return "The command never ran: icebath could not enter its working directory " + m[1] + " (" + m[2] + ") before running it, so a `cd` " +
		"inside the command cannot help. Pass `workdir` set to an accessible directory (on each call while this one stays unusable)."
}

// failureHint returns the first matching recovery hint from command output or exit code.
func failureHint(code int, output string, ceiling int) string {
	if code == 126 {
		if hint := wrapperCdHint(output); hint != "" {
			return hint
		}
	}
	window := strs.Head(output, hintScan)
	if window != "" {
		for _, hint := range outputHints() {
			if groups := hint.pattern.FindStringSubmatch(window); groups != nil {
				if text := hint.message(groups); text != "" {
					return text
				}
			}
		}
	}
	return exitHint(code, ceiling)
}

// maskingNotes warn when a trailing pipe consumer or || fallback hides an earlier failure's exit code.
var maskingNotes = [2]string{
	"exit_code 0 here is the last pipeline command's status (tail/head/cat/...), NOT the status from the command before the pipe, and the output contains failure indicators. Treat this run as FAILED until proven otherwise: re-run the command WITHOUT the pipe (output is auto-truncated and the full text is saved to a file, so piping through tail/head is never needed) to get the real exit code.",
	"exit_code 0 here is the `||` fallback's status (echo/true), NOT the status from the command before it, and the output contains failure indicators. Treat this run as FAILED until proven otherwise: re-run the command bare to get its real exit code.",
}

// Patterns that tell when a success exit code may hide a failure, compiled on first use.
var (
	orFallback   = lazyRegexp(`\|\|\s*(?:echo\b|printf\b|true\b|:\s|:$)`)
	pipeConsumer = lazyRegexp(`\|\s*(?:tail|head|cat|tee|less|more|wc|sort|uniq)\b[^|]*$`)
	// Strong failure indicators from common build and test tools.
	failureShapes = lazyRegexp(`(?:error\[E\d+\]|error: could not compile|error: aborting due to|Traceback \(most recent call last\)|(?m:^(?:=+ )?\d+ failed)|(?m:^FAILED (?:\S+::|\S+\.py))|compilation terminated\.|npm ERR!|BUILD FAILED|Build FAILED|FAILED: |(?m:^make(?:\[\d+\])?: \*\*\*))`)
)

// readonly lists commands that may print error-like text during normal non-failing runs.
var readonly = []string{"grep", "rg", "ag", "find", "ls", "cat", "head", "tail", "jq", "awk", "sed", "strings", "zcat", "journalctl", "dmesg",
	"echo", "printf"}

// head extracts the primary command name after any leading environment assignments.
func head(command string) string {
	for _, word := range strings.Fields(strings.TrimSpace(command)) {
		if !strings.Contains(word, "=") || strings.HasPrefix(word, "=") || strings.HasPrefix(word, "./") || strings.HasPrefix(word, "/") {
			return word[strings.LastIndex(word, "/")+1:]
		}
	}
	return ""
}

// pipedToConsumer reports whether command ends in a trailing output-consumer pipe.
func pipedToConsumer(command string) bool {
	loc := pipeConsumer().FindStringIndex(command)
	return loc != nil && !(loc[0] > 0 && command[loc[0]-1] == '|') && !(loc[0]+1 < len(command) && command[loc[0]+1] == '|')
}

// maskedSuccess warns if an exit code 0 likely masks an upstream failure in a pipeline or fallback.
func maskedSuccess(command, output string) string {
	window := strs.Head(output, hintScan)
	if command == "" || window == "" || slices.Contains(readonly, head(command)) || !failureShapes().MatchString(window) {
		return ""
	}
	switch {
	case pipedToConsumer(command):
		return maskingNotes[0]
	case orFallback().MatchString(command):
		return maskingNotes[1]
	}
	return ""
}

// fallbackNote tells the model that the working directory was gone and the command ran elsewhere, so relative paths resolved there.
func fallbackNote(f *terminal.Fallback) string {
	return "Working directory " + f.Requested + " no longer exists or is not accessible, so this command ran in " + f.Used +
		" instead and relative paths resolved there. Check where you are before anything destructive, and cd to the intended directory " +
		"explicitly."
}
