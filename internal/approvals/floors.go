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
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What no mode, yolo or answer lets through: the hardline rules, deleting icebath's own program, guessing the sudo password on stdin and the
// user's always-deny patterns; and the allowlist matching that lets whole commands through

// Always-deny pattern the command matches under any of its spellings, as the person wrote it, every ${NAME} kept, so that what says which
// rule blocked it never shows the value of a variable: matched as it reads for use, empty when none matches
func (r *reader) userDeny(cfg *config.Config, command string) string {
	// Each glob a rule reads as, beside the rule as it is written
	type glob struct{ pattern, written string }
	var rules []glob
	for _, rule := range items(cfg, approvalsconfig.Deny) {
		for _, used := range uses(rule) {
			rules = append(rules, glob{pattern: strings.ToLower(used), written: strings.TrimSpace(rule.Written)})
		}
	}
	if len(rules) == 0 {
		return ""
	}
	for _, variant := range r.denyVariants(command) {
		candidate := strings.ToLower(strings.TrimSpace(variant))
		for _, rule := range rules {
			if tools.Glob(candidate, rule.pattern) {
				return rule.written
			}
		}
	}
	return ""
}

func userDenyRefusal(pattern string) *tools.Refusal {
	return &tools.Refusal{Outcome: "user_deny", Message: "BLOCKED: this command matches the user-defined deny rule '" + pattern + "' (approvals.deny in " +
		"config.yaml). It cannot be executed via the agent, not even when approvals are skipped or off. Do NOT retry or rephrase this " +
		"command. The user has explicitly forbidden it."}
}

var blockedScript = regexp.MustCompile(`^blocked-.*\.sh$`)

// Saves a command too large to read as a script the user can review and run, empty when it can't be saved
func saveBlocked(cfg *config.Config, command string) string {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "blocked-scripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	if entries, err := os.ReadDir(dir); err == nil {
		cutoff := time.Now().Add(-7 * 24 * time.Hour)
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && !entry.IsDir() && blockedScript.MatchString(entry.Name()) && info.ModTime().Before(cutoff) {
				os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
	path := filepath.Join(dir, "blocked-"+strconv.FormatInt(time.Now().Unix(), 10)+"-"+strs.Random(4)+".sh")
	body := "#!/usr/bin/env bash\n# Auto-saved by icebath: this command exceeded the inline command\n# parser limit and was blocked from direct " +
		"execution. Review it,\n# then run it via: bash " + path + "\n" + command
	if !strings.HasSuffix(command, "\n") {
		body += "\n"
	}
	if fsx.Write(path, []byte(strings.ToValidUTF8(body, "�")), 0o644) != nil {
		return ""
	}
	return path
}

const recovery = " RECOVERY: this block fires on oversized/unparseable inline command payloads (heredocs, giant one-liners), not on the operation itself. "

func hardlineRefusal(cfg *config.Config, description, command string) *tools.Refusal {
	message := "BLOCKED (hardline): " + description + ". This command is on the unconditional blocklist and cannot be executed via the agent, not " +
		"even when approvals are skipped, off, or approved by a scheduled job's mode. If you genuinely need to run it, run it yourself in a terminal " +
		"outside the agent."
	if description == parserLimit || description == malformedExec {
		if saved := saveBlocked(cfg, command); command != "" && saved != "" {
			message += recovery + "Your command was saved to " + saved + ". Review it, then run: terminal(command=\"bash " + saved + "\"). Do not retry inline."
		} else {
			message += recovery + "Write the script to a file with write_file, then run it: terminal(command=\"bash /path/script.sh\") or \"python3 " +
				"/path/script.py\". Do not retry inline."
		}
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
// own beside it in ICEBATH_REAL_HOME, else the profile's own variables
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

// Variables a part of a command sets for the parts after it, such as X=dir or export X=dir; nil for a part that does anything else
func assignments(words []string) map[string]string {
	if len(words) > 0 && declarers[words[0]] {
		words = words[1:]
	}
	if len(words) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, word := range words {
		if !envAssign.MatchString(word) {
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
		words, err := splitPunct(segment, "", false)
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
			!strings.HasPrefix(words[0], "/") && envAssign.MatchString(words[0])) {
			words = words[1:]
		}
		if len(words) == 0 {
			continue
		}
		name := strings.ToLower(base(strings.ReplaceAll(words[0], `\`, "/")))
		if name == "find" && findDeletes.MatchString(segment) || deleters[name] {
			for _, word := range words[1:] {
				if !strings.HasPrefix(word, "-") && hit(word) {
					return "the icebath binary this runtime is running from"
				}
			}
		}
	}
	return ""
}

// What no mode, yolo or answer lets through, nil when none of it applies
func (r *reader) floor(cfg *config.Config, command string, sudoPassword bool) *tools.Refusal {
	if description := r.hardline(command); description != "" {
		log.Warn().Str("description", description).Str("command", strs.Head(command, logged)).Msg("Hardline block")
		return hardlineRefusal(cfg, description, command)
	}
	if target := deletesRuntime(cfg, command); target != "" {
		log.Warn().Str("target", target).Str("command", strs.Head(command, logged)).Msg("Runtime self-delete block")
		return hardlineRefusal(cfg, "recursive/any delete of "+target, command)
	}
	if description := r.sudoGuess(command, sudoPassword); description != "" {
		log.Warn().Str("description", description).Str("command", strs.Head(command, logged)).Msg("Sudo stdin guard block")
		return sudoRefusal(description)
	}
	if pattern := r.userDeny(cfg, command); pattern != "" {
		log.Warn().Str("rule", pattern).Str("command", strs.Head(command, logged)).Msg("User deny rule blocked command")
		return userDenyRefusal(pattern)
	}
	return nil
}

// Characters of a command a log line keeps
const logged = 200

const shellControls = "\n\r;&|<>`$()"

var reinterpreted = regexp.MustCompile(`(?:^|[ \t])(?:-[^-\s]*[ce]|--(?:command|eval))(?:[= \t]|$)`)

// Whether the command is too compound for an allowlisted command or glob to let it through, quotes taken into account
func compound(command string) bool {
	var quote rune
	escapedControl := false
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if ch == '\\' && quote != '\'' {
			if i+1 < len(runes) && strings.ContainsRune(shellControls, runes[i+1]) {
				escapedControl = true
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
			} else if strings.ContainsRune(shellControls, ch) {
				escapedControl = true
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '$':
			if i+1 < len(runes) && runes[i+1] == '(' {
				return true
			}
		case strings.ContainsRune(shellControls, ch) && ch != '(' && ch != ')':
			return true
		}
	}
	return quote != 0 || escapedControl && reinterpreted.MatchString(command)
}

// Whether the allowlist holds the command as it is, or a glob it matches, each entry read as it reads for use
func allowlisted(cfg *config.Config, command string) bool {
	command = strings.TrimSpace(command)
	if command == "" || compound(command) {
		return false
	}
	for _, entry := range items(cfg, approvalsconfig.Allowlist) {
		for _, pattern := range uses(entry) {
			if command == pattern || strings.ContainsAny(pattern, "*?[") && tools.Glob(command, pattern) {
				return true
			}
		}
	}
	return false
}
