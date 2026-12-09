package approvals

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What no mode, yolo or answer lets through: the hardline rules, deleting icebath's own program, guessing the sudo password on stdin and the
// user's always-deny patterns. And the allowlist matching that lets whole commands through

// Always-deny pattern the command matches under any of its spellings, as the user wrote it, every ${NAME} kept, so that what says which
// rule blocked it never shows the value of a variable: matched as it reads for use, case ignored. detect.ParserLimit when there are rules
// and the reader could not check them against all of the command, empty when none matches
func userDeny(r *detect.Reader, cfg *config.Config, command string) string {
	// Each glob a rule reads as, nil for one that matches nothing, beside the rule as it is written
	type glob struct {
		pattern *regexp.Regexp
		written string
	}
	var rules []glob
	for _, rule := range items(cfg, approvalsconfig.Deny) {
		for _, used := range uses(rule) {
			rules = append(rules, glob{pattern: tools.CompileGlob(strings.ToLower(used)), written: strings.TrimSpace(rule.Written)})
		}
	}
	if len(rules) == 0 {
		return ""
	}
	matched := ""
	complete := r.ReadDeny(command, func(variant string) bool {
		candidate := strings.ToLower(strings.TrimFunc(variant, strs.Space))
		for _, rule := range rules {
			if rule.pattern != nil && rule.pattern.MatchString(candidate) {
				matched = rule.written
				return false
			}
		}
		return true
	})
	switch {
	case matched != "":
		return matched
	case !complete:
		return detect.ParserLimit
	}
	return ""
}

// Refusal of a command an always-deny rule matches, or of one the rules could not be checked against whole when the pattern is
// detect.ParserLimit
func userDenyRefusal(pattern string) *tools.Refusal {
	if pattern == detect.ParserLimit {
		return &tools.Refusal{Outcome: "user_deny", Message: "BLOCKED: this command is too deeply nested or too large for the approvals.deny " +
			"rules to be checked against all of it, so it cannot be executed via the agent, not even when approvals are skipped or off. Do " +
			"NOT retry or rephrase it: run smaller, simpler commands."}
	}
	return &tools.Refusal{Outcome: "user_deny", Message: "BLOCKED: this command matches the user-defined deny rule '" + pattern + "' (approvals.deny in " +
		"config.yaml). It cannot be executed via the agent, not even when approvals are skipped or off. Do NOT retry or rephrase this " +
		"command. The user has explicitly forbidden it."}
}

var blockedScript = regexp.MustCompile(`^blocked-.*\.sh$`)

// Saves a command too large or too deeply nested to read as a script for the user to review, empty when it can't be saved. The file is no
// way around the block: running it runs a script the guard never read, so neither the file nor the refusal tells anyone to run it. Saved
// scripts older than a week are removed first
func saveBlocked(cfg *config.Config, command string) string {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "blocked-scripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Debug().Err(err).Msg("Failed to save blocked payload")
		return ""
	}
	if entries, err := os.ReadDir(dir); err == nil {
		cutoff := time.Now().Add(-7 * 24 * time.Hour)
		for _, entry := range entries {
			if !blockedScript.MatchString(entry.Name()) {
				continue
			}
			// A regular file, or a link to one, as it is at the end of any link
			old := filepath.Join(dir, entry.Name())
			if info, err := os.Stat(old); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
				os.Remove(old)
			}
		}
	}
	path := filepath.Join(dir, "blocked-"+strconv.FormatInt(time.Now().Unix(), 10)+"-"+strs.Random(4)+".sh")
	body := "#!/usr/bin/env bash\n# Auto-saved by icebath: this command exceeded the inline command\n# parser limit and was blocked from direct " +
		"execution. The approval\n# guard has not read it: review all of it before running it yourself.\n" + command
	if !strings.HasSuffix(command, "\n") {
		body += "\n"
	}
	if err := fsx.Write(path, []byte(strings.ToValidUTF8(body, "�")), 0o644); err != nil {
		log.Debug().Err(err).Msg("Failed to save blocked payload")
		return ""
	}
	return path
}

// What a block of a payload too large or too deeply nested to read tells the model to do instead, around where its command was saved.
// Running the payload from a file runs a script the guard never read, so the steps never offer that
const (
	recoveryPrefix = " RECOVERY: this block fires on oversized or too deeply nested inline command payloads (heredocs, giant one-liners), not " +
		"on the operation itself. "
	recoverySteps = "Split the work into smaller commands the guard can read, or ask the user to run it themselves. Do not run the payload " +
		"from a file to get around this check, and do not retry inline."
)

func hardlineRefusal(cfg *config.Config, description, command string) *tools.Refusal {
	message := "BLOCKED (hardline): " + description + ". This command is on the unconditional blocklist and cannot be executed via the agent, not " +
		"even when approvals are skipped, off, or approved by a scheduled job's mode. If you genuinely need to run it, run it yourself in a terminal " +
		"outside the agent."
	// A block that fires on the size or nesting of the payload rather than on the operation, a quick re-read of a command too complex to
	// scan included, is followed by blind retries: it says what to do instead, and saves the payload for the user
	if description == detect.ParserLimit || description == detect.MalformedExec || strings.HasSuffix(description, detect.FallbackSuffix) {
		message += recoveryPrefix
		if command != "" {
			if saved := saveBlocked(cfg, command); saved != "" {
				message += "Your command was saved to " + saved + " for the user to review. "
			}
		}
		message += recoverySteps
	}
	return &tools.Refusal{Outcome: "hardline", Message: message}
}

func sudoRefusal(description string) *tools.Refusal {
	return &tools.Refusal{Outcome: "hardline", Message: "BLOCKED: " + description + ". Do not pipe passwords to 'sudo -S', which is a brute-force " +
		"attack vector. Set Sudo in /sandbox (or SUDO_PASSWORD in the environment icebath runs in) if the agent " +
		"needs passwordless sudo, or run the sudo command manually in your own terminal."}
}

var (
	runtimeSegments = regexp.MustCompile(`\n|&&|\|\||[;|]`)
	runtimePrefixes = strs.Set("sudo", "command", "nohup", "exec", "env", "nice", "time")
	deleters        = strs.Set("rm", "rmdir", "rd", "del", "erase", "remove-item", "ri")
	findDeletes     = regexp.MustCompile(`(?i)(?:^|\s)-(?:delete|exec\s+rm\b)`)
	posixDrive      = regexp.MustCompile(`^/(?:(mnt)/)?([a-zA-Z])/([^\n]+)\n?$`)
)

// One form of a path for comparing with icebath's own program: quotes taken off, ~ and the variables expanded as the environment getenv
// reads has them, the user's own home for ~ when getenv is nil, links followed
func runtimePath(raw string, getenv func(string) string) string {
	path := strings.TrimSpace(raw)
	if path == "" {
		return ""
	}
	if len(path) >= 2 && path[0] == path[len(path)-1] && (path[0] == '"' || path[0] == '\'') {
		path = path[1 : len(path)-1]
	}
	if getenv == nil {
		path = fsx.ExpandHome(path)
	} else {
		path = os.Expand(fsx.ExpandFrom(path, getenv), getenv)
	}
	if runtime.GOOS == "windows" {
		if m := posixDrive.FindStringSubmatch(path); m != nil {
			path = m[2] + `:\` + m[3]
		}
		path = strings.ReplaceAll(path, "/", `\`)
	}
	path = fsx.Resolved(path)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}

// Program icebath runs from, as runtimePath spells it
var program = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return runtimePath(exe, nil)
}()

// Whether either path is the other or lies under it
func overlap(a, b string) bool {
	return a != "" && b != "" && (fsx.Within(a, b) || fsx.Within(b, a))
}

// Variable of the environment the profile's commands run in, read once something asks: the home the terminal gives them and the user's
// own beside it in ICEBATH_REAL_HOME, otherwise the profile's own variables
func commandEnv(cfg *config.Config) func(string) string {
	homes := sync.OnceValue(func() [2]string {
		env := cfg.Environ()
		return [2]string{terminal.SubprocessHome(cfg, env), terminal.RealHome(cfg, env)}
	})
	return func(name string) string {
		switch {
		case name == "HOME" && homes()[0] != "":
			return homes()[0]
		case name == "ICEBATH_REAL_HOME" && homes()[1] != "":
			return homes()[1]
		}
		return cfg.Getenv(name)
	}
}

// Variables a part of a command sets for the parts after it, such as X=dir or export X=dir. nil for a part that does anything else
func assignments(words []string) map[string]string {
	if len(words) > 0 && declarers[words[0]] {
		words = words[1:]
	}
	if len(words) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, word := range words {
		if !shell.Assigns(word) {
			return nil
		}
		name, value, _ := strings.Cut(word, "=")
		out[name] = value
	}
	return out
}

// Builtins that set the variables named after them
var declarers = strs.Set("export", "readonly", "declare", "typeset", "local")

// What of icebath's own program the command would delete, empty when nothing: its words expanded as the shell of the profile's commands
// expands them, with the variables the command sets before them
func deletesRuntime(cfg *config.Config, command string) string {
	if strings.TrimSpace(command) == "" || program == "" {
		return ""
	}
	env, set := commandEnv(cfg), map[string]string{}
	getenv := func(name string) string {
		if value, ok := set[name]; ok {
			return value
		}
		return env(name)
	}
	hit := func(word string) bool { return overlap(runtimePath(word, getenv), program) }
	for _, segment := range runtimeSegments.Split(command, -1) {
		words, err := shell.SplitPunct(segment, "", false)
		if err != nil {
			words = strings.Fields(segment)
		}
		if assigned := assignments(words); assigned != nil {
			for name, value := range assigned {
				set[name] = os.Expand(fsx.ExpandFrom(value, getenv), getenv)
			}
			continue
		}
		for len(words) > 0 && (runtimePrefixes[words[0]] || strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "-") &&
			!strings.HasPrefix(words[0], "/") && shell.Assigns(words[0])) {
			words = words[1:]
		}
		if len(words) == 0 {
			continue
		}
		name := strings.ToLower(shell.Base(strings.ReplaceAll(words[0], `\`, "/")))
		if name == "find" && findDeletes.MatchString(segment) || deleters[name] {
			for _, word := range words[1:] {
				if !strings.HasPrefix(word, "-") && hit(word) {
					return "this runtime's own icebath binary"
				}
			}
		}
	}
	return ""
}

// What no mode, yolo or answer lets through, nil when none of it applies. passwordSet says the profile gives sudo its password
func floor(r *detect.Reader, cfg *config.Config, command string, passwordSet bool) *tools.Refusal {
	if description := r.Hardline(command); description != "" {
		log.Warn().Str("description", description).Str("command", strs.Head(command, logged)).Msg("Hardline block")
		return hardlineRefusal(cfg, description, command)
	}
	if target := deletesRuntime(cfg, command); target != "" {
		log.Warn().Str("target", target).Str("command", strs.Head(command, logged)).Msg("Runtime self-delete block")
		return hardlineRefusal(cfg, "recursive/any delete targeting "+target, command)
	}
	if description := r.SudoStdin(command, passwordSet); description != "" {
		log.Warn().Str("description", description).Str("command", strs.Head(command, logged)).Msg("Sudo stdin guard block")
		return sudoRefusal(description)
	}
	if pattern := userDeny(r, cfg, command); pattern != "" {
		log.Warn().Str("rule", pattern).Str("command", strs.Head(command, logged)).Msg("User deny rule blocked command")
		return userDenyRefusal(pattern)
	}
	return nil
}

// Characters of a command a log line keeps
const logged = 200

// Characters that make a command compound outside quotes. Inside quotes or behind a backslash they are literal to the shell that runs
// the command, and run again only when an option such as -c, -e or --eval hands the quoted text to another interpreter, or when bash
// evaluates the quoted text as an array subscript
const shellControls = "\n\r;&|<>`$()"

// An option that hands the argument after it to another interpreter: -c, -e and every bundle ending in one, --command, --eval
var reinterpreted = regexp.MustCompile(`(?:^|[ \t])(?:-[^-` + strs.SpaceClass + `]*[ce]|--(?:command|eval))(?:[= \t]|$)`)

// Bash builtins that evaluate an operand as an array subscript or an arithmetic expression, which runs a $(...) or a backquote the shell
// kept literal inside single quotes (test -v 'a[$(cmd)]'), by the option that must be there too, empty when none must
var subscriptEvaluators = map[string]string{"test": "-v", "[": "-v", "[[": "", "printf": "-v", "unset": "", "read": "", "declare": "",
	"typeset": "", "local": "", "let": ""}

var (
	// An assignment to an array element, a[...]=v, whose subscript is evaluated too
	subscriptAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\[.*\]\+?=`)
	// Words before the command that leave it the command: builtin, command and time with their options after them, and !
	commandPrefixes = strs.Set("builtin", "command", "time", "!")
)

// Whether the command runs a builtin that evaluates an operand as an array subscript, or assigns to an array element, its words read as
// the shell dequotes them so 'test' '-v', t"es"t and \test count. A command whose quotes don't close counts, as it can't be read
func subscripted(command string) bool {
	words, err := strs.Shell(strings.ReplaceAll(command, "\\\n", ""))
	if err != nil {
		return true
	}
	for len(words) > 0 {
		word := words[0]
		if subscriptAssignment.MatchString(word) {
			return true
		}
		switch {
		case commandPrefixes[word]:
			words = words[1:]
			for word != "!" && len(words) > 0 && strings.HasPrefix(words[0], "-") {
				words = words[1:]
			}
			continue
		case shell.Assigns(word):
			words = words[1:]
			continue
		}
		break
	}
	if len(words) == 0 {
		return false
	}
	required, evaluates := subscriptEvaluators[words[0]]
	if !evaluates {
		return false
	}
	if required == "" {
		return true
	}
	// printf -vNAME counts, and so does a glob such as -? or -[v] that a file named -v in the folder turns into the option
	for _, word := range words[1:] {
		if strings.HasPrefix(word, required) || tools.Glob(required, word) {
			return true
		}
	}
	return false
}

// Whether the command is too compound for an allowlisted command or glob to let it through, quotes taken into account: a control
// character outside quotes, a substitution, a $ or a backquote inside double quotes, a quote left open, or a quoted or escaped control
// character that runs again, under an option that hands it to another interpreter, a builtin that evaluates it as a subscript, or a ${...},
// $[...] or brace expansion outside quotes that re-expands it. $'...' and $"..." are read as the shell reads them first
func compound(command string) bool {
	command = shell.ExpandANSIC(command)
	var quote byte
	reinterpretable, expansion := false, false
	evaluates := subscripted(command)
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if ch == '\\' && quote != '\'' {
			if i+1 < len(command) && strings.IndexByte(shellControls, command[i+1]) >= 0 {
				reinterpretable = true
			}
			i++
			continue
		}
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			} else if quote == '"' && (ch == '`' || ch == '$') {
				return true
			} else if strings.IndexByte(shellControls, ch) >= 0 {
				reinterpretable = true
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '$':
			if i+1 < len(command) && command[i+1] == '(' {
				return true
			}
			if i+1 < len(command) && (command[i+1] == '{' || command[i+1] == '[') {
				expansion = true
			}
		case ch == '{':
			expansion = true
		case strings.IndexByte(shellControls, ch) >= 0 && ch != '(' && ch != ')':
			return true
		}
	}
	switch {
	case quote != 0:
		return true
	case (evaluates || expansion) && reinterpretable:
		return true
	}
	return reinterpretable && reinterpreted.MatchString(command)
}

// Entry of the allowlist that lets the command through as it is written, every ${NAME} kept: one that reads for use as the command, or as
// a glob the command matches. Empty when none does, or when the command is too compound for any to
func allowlistEntry(cfg *config.Config, command string) string {
	command = strings.TrimFunc(command, strs.Space)
	if command == "" || compound(command) {
		return ""
	}
	for _, entry := range items(cfg, approvalsconfig.Allowlist) {
		for _, pattern := range uses(entry) {
			if command == pattern || strings.ContainsAny(pattern, "*?[") && tools.Glob(command, pattern) {
				return strings.TrimSpace(entry.Written)
			}
		}
	}
	return ""
}
