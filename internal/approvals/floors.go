package approvals

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hardline bypass-proof floor checks (deleting icebath, sudo password guesses on stdin, and approvals.deny) and allowlist matching.

// userDeny returns the matching approvals.deny pattern using ${NAME} literals, detect.ParserLimit if rules could not inspect the full
// command within their bounds, detect.ScanIncomplete if the command runs a program the rules cannot see (a script piped from a
// download, a command built at run time), or "" if none matches.
func userDeny(r *detect.Reader, cfg *config.Config, command string) string {
	// Pair each expanded glob rule (or nil when invalid) with its raw pattern.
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
	case r.DenyUnread(command) != "":
		return detect.ScanIncomplete
	}
	return ""
}

// userDenyRefusal builds the refusal for a matched approvals.deny rule or detect.ParserLimit.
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

// saveBlocked writes an oversized or deeply nested command to a review script and returns its path (or "" on failure), pruning scripts older than one week.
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
			// Follow symlinks to verify the entry is a regular file.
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

// Guidance added when a block triggers on command size or nesting so the model does not retry or execute the saved review file.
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
	// Blocks triggered by payload size or nesting (including parser-limit failures) append recovery steps and save the command for review.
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

// floor runs all bypass-proof checks and returns a refusal or nil. cwd defaults to the process directory, and passwordSet indicates a
// configured sudo password. Every check evaluates the command starting from r's carried shell state.
func floor(r *detect.Reader, cfg *config.Config, command, cwd string, passwordSet bool) *tools.Refusal {
	if description := r.Hardline(command); description != "" {
		log.Warn().Str("description", description).Str("command", strs.Head(command, logged)).Msg("Hardline block")
		return hardlineRefusal(cfg, description, command)
	}
	if target := deletesRuntimeIn(cfg, command, cwd, r.Carried()); target != "" {
		log.Warn().Str("target", target).Str("command", strs.Head(command, logged)).Msg("Runtime self-protection block")
		description, _, _ := runtimeVerdict(target)
		return hardlineRefusal(cfg, description, command)
	}
	if description := r.SudoStdin(command, passwordSet); description != "" {
		log.Warn().Str("description", description).Str("command", strs.Head(command, logged)).Msg("Sudo stdin guard block")
		return sudoRefusal(description)
	}
	// Any program invisible to deny rules falls through to the scan-incomplete verdict from the hardline detector.
	if pattern := userDeny(r, cfg, command); pattern != "" && pattern != detect.ScanIncomplete {
		log.Warn().Str("rule", pattern).Str("command", strs.Head(command, logged)).Msg("User deny rule blocked command")
		return userDenyRefusal(pattern)
	}
	return nil
}

// Maximum command characters included in a log line.
const logged = 200

// Shell control characters that make an unquoted command compound; inside quotes they only execute under -c/-e/--eval or bash array subscripts.
const shellControls = "\n\r;&|<>`$()"

// Options that pass the following argument to another interpreter (-c, -e, bundled flags ending in c/e, --command, --eval).
var reinterpreted = regexp.MustCompile(`(?:^|[ \t])(?:-[^-` + strs.SpaceClass + `]*[ce]|--(?:command|eval))(?:[= \t]|$)`)

// Bash builtins that evaluate an operand as an array subscript or arithmetic expression (running $(...) or backticks inside single quotes), mapped to required flag if any.
var subscriptEvaluators = map[string]string{"test": "-v", "[": "-v", "[[": "", "printf": "-v", "unset": "", "read": "", "declare": "",
	"typeset": "", "local": "", "let": ""}

var (
	// Array element assignment a[...]=v also evaluates its subscript.
	subscriptAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\[.*\]\+?=`)
	// Command prefix keywords/builtins allowed before the actual command name.
	commandPrefixes = strs.Set("builtin", "command", "time", "!")
)

// subscripted reports whether command runs a subscript-evaluating builtin or array assignment (with dequoted words), or has unclosed quotes.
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
	// printf -vNAME and globs like -? or -[v] matching a file named -v also trigger subscript evaluation.
	for _, word := range words[1:] {
		if strings.HasPrefix(word, required) || tools.Glob(required, word) {
			return true
		}
	}
	return false
}

// compound reports whether command contains unquoted control characters, substitutions, double-quoted $ or backticks, unclosed quotes, reinterpreted options, subscript evaluation, or unquoted ${...}/$[...]/brace expansions.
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
		case strings.IndexByte(shellControls, ch) >= 0:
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

// allowlistEntry returns the matching config allowlist entry with ${NAME} literals preserved, or "" when none matches or command is compound.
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
