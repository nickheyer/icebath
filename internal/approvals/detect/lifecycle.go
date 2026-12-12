package detect

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"
	"golang.org/x/text/cases"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Lifecycle guard rejecting commands and referenced scripts that stop, restart, or kill the host gateway process.

// Matches direct commands targeting the gateway lifecycle.
var lifecyclePattern = regexp2.MustCompile(dialect(
	`(?i)(?:(?<![/\w.\-])icebath(?:\.(?:exe|cmd|bat|com|ps1))?\s+gateway\s+(?:restart|stop|uninstall)\b)`+
		`|(?:launchctl\s+(?:kickstart|unload|load|stop|restart|submit|bootstrap|bootout|remove|disable)\b[^\n]*\bicebath[.\-]?gateway)`+
		`|(?:systemctl\s+(?:-\S+\s+)*(?:restart|stop|start)\b[^\n]*\bicebath[.\-]?gateway)`+
		`|(?:\b(?:p?kill|taskkill|stop-process)\b[^\n]*\bicebath\b[^\n]*\bgateway)`+
		`|(?:\b(?:p?kill|taskkill|stop-process)\b[^\n]*\bgateway\b[^\n]*\bicebath)`), regexp2.None)

// Matches gateway restart/stop with an explicit profile flag, flagged only when targeting the active profile.
var profileLifecycle = regexp2.MustCompile(dialect(
	`(?i)icebath\s+(?:-\S++(?:\s++(?!-\S)\S++)?\s++)*(?:--profile=([^\s]+)|(?:-p|--profile)\s+([^\s]+))(?:\s++-\S++(?:\s++(?!-\S)\S++)?)*\s+gateway\s+(?:restart|stop)`),
	regexp2.None)

// Lowercased executable basename of the current host process.
var hostImage = func() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	return pythonLowerName(filepath.Base(exe))
}()

var (
	interpreterImage = regexp.MustCompile(`^pythonw?(?:\p{Nd}+(?:\.\p{Nd}+)*)?(?:\.exe)?\n?$`)
	ereTail          = regexp.MustCompile(`[.*+?\\\[\](){}|].*\n?$`)
	wildcardsOnly    = regexp.MustCompile(`^[.*+?$` + strs.SpaceClass + `]*$`)
	killVerb         = regexp2.MustCompile(dialect(`(?i)\b(?:kill|taskkill|stop-process)\b`), regexp2.None)
	gatewayCmdline   = regexp2.MustCompile(dialect(`(?i)icebath_cli|\bicebath\b[^\n]*\bgateway\b|\bgateway\b[^\n]*\bicebath\b`), regexp2.None)
	taskkillFilter   = regexp2.MustCompile(dialect(`(?i)^\s*['"]?imagename\s+eq\s+(\S+)`), regexp2.None)
	continuation     = regexp.MustCompile(`\\\r?\n[ \t]*`)
	listPunctuation  = regexp.MustCompile(`[\[\],]+`)
	launchctlVerb    = regexp2.MustCompile(dialect(`(?i)\blaunchctl\s+(?:kickstart|unload|load|stop|restart|bootout|kill|disable|remove)\b`), regexp2.None)
	gatewayLabel     = regexp2.MustCompile(dialect(`(?i)\bicebath[.\-]?gateway\b`), regexp2.None)
	dotArgument      = regexp.MustCompile(`^\.[A-Za-z]`)
	pipeToShell      = regexp2.MustCompile(dialect(`\|\s*&?\s*(?:sudo\s+)?(?:sh|bash|dash|ksh|zsh|xargs|eval|source)\b`), regexp2.None)
)

var pkillArgOptions = strs.Set("-g", "--pgroup", "-G", "--group", "-P", "--parent", "-s", "--session", "-t", "--terminal", "-u", "--euid", "-U",
	"--uid", "-F", "--pidfile", "--ns", "--nslist", "-d", "--delimiter", "--signal", "-O", "--older", "-r", "--runstates", "--cgroup", "-A",
	"--ignore-ancestors")

var killerArgOptions = map[string]map[string]bool{
	"pkill":   pkillArgOptions,
	"pgrep":   pkillArgOptions,
	"killall": strs.Set("-s", "--signal", "-u", "--user", "-o", "--older-than", "-y", "--younger-than", "-n", "--ns", "-Z", "--context"),
	"pidof":   strs.Set("-o", "--omit-pid", "-S", "--separator"),
}

var (
	nameKillers     = strs.Set("pkill", "killall", "taskkill", "stop-process")
	nameEnumerators = strs.Set("pgrep", "pidof", "get-process")
	// Argument patterns indicating an operand may execute shell code inside a data sink.
	unsafeDataMarkers = []string{"`", "$(", "<(", ">(", `\!`}
	// Transparent command wrappers and their value-taking options/leading operand counts.
	transparent       = strs.Set("sudo", "doas", "env", "nohup", "setsid", "nice", "ionice", "stdbuf", "timeout", "exec", "command", "builtin", "eatmydata", "pkexec", "su", "runuser", "setpriv", "systemd-run", "nsenter", "unshare")
	transparentValues = map[string]map[string]bool{
		"sudo":        strs.Set("-u", "-g", "-U", "-C", "-p", "-r", "-t", "-T", "--user", "--group", "--prompt"),
		"doas":        strs.Set("-u", "-C"),
		"env":         strs.Set("-u", "--unset", "-S", "--split-string", "-C", "--chdir"),
		"nice":        strs.Set("-n", "--adjustment"),
		"ionice":      strs.Set("-c", "-n", "-p", "--class", "--classdata"),
		"stdbuf":      strs.Set("-i", "-o", "-e", "--input", "--output", "--error"),
		"timeout":     strs.Set("-s", "-k", "--signal", "--kill-after"),
		"pkexec":      strs.Set("--user"),
		"su":          strs.Set("-s", "--shell", "-g", "--group", "-G", "--supp-group"),
		"runuser":     strs.Set("-u", "--user", "-s", "--shell", "-g", "--group", "-G", "--supp-group"),
		"setpriv":     strs.Set("--reuid", "--regid", "--groups", "--inh-caps", "--ambient-caps", "--bounding-set", "--selinux-label", "--apparmor-profile"),
		"systemd-run": strs.Set("-u", "--unit", "-p", "--property", "-E", "--setenv", "--slice", "--description", "--uid", "--gid", "--on-calendar", "--service-type"),
		"nsenter":     strs.Set("-t", "--target", "-S", "--setuid", "-G", "--setgid", "-r", "--root", "-w", "--wd"),
		"unshare":     strs.Set("--map-user", "--map-group", "--setgroups", "-R", "--root", "-w", "--wd"),
	}
	transparentOperands = map[string]int{"timeout": 1}
)

const maxPeels = 8

// hostName reports whether value matches the host binary or Python interpreter image name.
func hostName(value string, substring bool) bool {
	name := strings.TrimSuffix(pythonLowerName(strings.Trim(strings.TrimFunc(value, strs.Space), `"'`)), ".exe")
	if name == "" {
		return false
	}
	if strings.HasSuffix(name, "*") {
		prefix := strings.TrimRight(name, "*")
		return strings.HasPrefix("python", prefix) || strings.HasPrefix(hostImage, prefix)
	}
	if interpreterImage.MatchString(name) || name == strings.TrimSuffix(hostImage, ".exe") {
		return true
	}
	return substring && len(name) >= 2 && strings.HasPrefix("python", name)
}

// reachesHost reports whether a pkill-style pattern targets the host process name or command line.
func reachesHost(pattern string, fullCmdline, exact bool) bool {
	core := strings.TrimLeft(strings.Trim(strings.TrimSpace(pattern), `"'`), "^")
	core = strings.TrimSuffix(core, "$")
	head, rest := core, ""
	if fullCmdline {
		head, rest, _ = strings.Cut(core, " ")
	}
	if !hostName(head, !exact) {
		if loc := ereTail.FindStringIndex(head); loc != nil {
			rest = head[loc[0]:] + " " + rest
			head = head[:loc[0]]
		}
	}
	if !hostName(head, !exact) {
		return fullCmdline && matches(gatewayCmdline, core)
	}
	return strings.TrimFunc(rest, strs.Space) == "" || wildcardsOnly.MatchString(rest) || strings.Contains(pythonLowerName(rest), "icebath")
}

// killerReachesHost reports whether a process killer or enumerator targets the host process.
func killerReachesHost(name string, args []string) bool {
	switch name {
	case "pkill", "pgrep", "killall", "pidof":
		has := func(options ...string) bool {
			return slices.ContainsFunc(args, func(arg string) bool { return slices.Contains(options, arg) })
		}
		exact := name == "pidof" || (name == "killall") != has("-r", "--regexp", "-x", "--exact")
		full := (name == "pkill" || name == "pgrep") && has("-f", "--full")
		var operands []string
		for i := 0; i < len(args); {
			arg := args[i]
			if arg == "--" {
				operands = append(operands, args[i+1:]...)
				break
			}
			if killerArgOptions[name][arg] {
				i += 2
				continue
			}
			if !strings.HasPrefix(arg, "-") {
				operands = append(operands, arg)
			}
			i++
		}
		return slices.ContainsFunc(operands, func(op string) bool { return reachesHost(op, full, exact) })
	case "taskkill":
		for i := 0; i+1 < len(args); i++ {
			option, value := strings.TrimLeft(pythonLowerName(args[i]), "/-"), args[i+1]
			if option == "im" && hostName(value, false) {
				return true
			}
			if m, _ := taskkillFilter.FindStringMatch(value); option == "fi" && m != nil && hostName(m.GroupByNumber(1).String(), false) {
				return true
			}
		}
		return false
	}
	var values []string
	for i, arg := range args {
		option, inline, _ := strings.Cut(arg, ":")
		switch lower := pythonLowerName(option); {
		case lower == "-name" || lower == "-processname" || lower == "-n":
			switch {
			case inline != "":
				values = append(values, inline)
			case i+1 < len(args):
				values = append(values, args[i+1])
			default:
				values = append(values, "")
			}
		case name == "get-process" && !strings.HasPrefix(arg, "-") && (i == 0 || !strings.HasPrefix(args[i-1], "-")):
			values = append(values, arg)
		}
	}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if hostName(part, false) {
				return true
			}
		}
	}
	return false
}

// segmentKillsHost reports whether a command segment invokes any process killer against the host process.
func segmentKillsHost(tokens []string, killers map[string]bool) bool {
	var candidates []int
	if index, ok := executedIndex(tokens); ok {
		candidates = append(candidates, index)
	}
	for i, token := range tokens {
		if killers[strings.TrimSuffix(pythonLowerName(executableName(token)), ".exe")] {
			candidates = append(candidates, i)
		}
	}
	for _, at := range candidates {
		name := strings.TrimSuffix(pythonLowerName(executableName(tokens[at])), ".exe")
		if killers[name] && killerReachesHost(name, tokens[at+1:]) {
			return true
		}
	}
	return false
}

// ContainsHostKill reports whether text contains a process-killing command targeting the host process.
func ContainsHostKill(text string) bool {
	normalized := continuation.ReplaceAllString(text, " ")
	verb := matches(killVerb, normalized)
	for _, segment := range lifecycleSegments(normalized) {
		joined := strings.Join(segment, " ")
		candidates := [][]string{segment}
		if stripped := listPunctuation.ReplaceAllString(joined, " "); stripped != joined {
			candidates = append(candidates, strings.Fields(stripped))
		}
		for _, tokens := range candidates {
			if segmentKillsHost(tokens, nameKillers) || verb && segmentKillsHost(tokens, nameEnumerators) {
				return true
			}
		}
	}
	return false
}

// ContainsLifecycle reports whether text stops, restarts, or uninstalls the gateway for profile, or kills the host process.
// Only cat heredoc bodies are treated as passive data, whereas python and osascript heredocs may execute shell commands.
func ContainsLifecycle(text, profile string) bool {
	if text == "" {
		return false
	}
	normalized := continuation.ReplaceAllString(terminal.StripDataHeredocs(text), " ")
	if matches(lifecyclePattern, normalized) {
		return true
	}
	if m, err := profileLifecycle.FindStringMatch(normalized); err == nil && m != nil {
		named := m.GroupByNumber(1).String()
		if named == "" {
			named = m.GroupByNumber(2).String()
		}
		if named = strings.Trim(strings.TrimSpace(named), `"'`); profile != "" && cases.Fold().String(named) == cases.Fold().String(strings.TrimSpace(profile)) {
			return true
		}
	}
	for _, segment := range lifecycleSegments(normalized) {
		joined := strings.Join(segment, " ")
		if joined != "" && matches(lifecyclePattern, joined) {
			return true
		}
		if stripped := listPunctuation.ReplaceAllString(joined, " "); stripped != joined && matches(lifecyclePattern, stripped) {
			return true
		}
	}
	return matches(launchctlVerb, normalized) && matches(gatewayLabel, normalized) || ContainsHostKill(normalized)
}

// FirstLifecycle returns the command-shaped span ContainsLifecycle keys on, for refusal text, from the raw text or a shell-tokenized
// segment. It returns "" when only the profile-flag, split-label launchctl or host-kill pass fired.
func FirstLifecycle(text string) string {
	normalized := continuation.ReplaceAllString(terminal.StripDataHeredocs(text), " ")
	if m, err := lifecyclePattern.FindStringMatch(normalized); err == nil && m != nil {
		return m.String()
	}
	for _, segment := range lifecycleSegments(normalized) {
		joined := strings.Join(segment, " ")
		for _, candidate := range []string{joined, listPunctuation.ReplaceAllString(joined, " ")} {
			if m, err := lifecyclePattern.FindStringMatch(candidate); err == nil && m != nil {
				return m.String()
			}
		}
	}
	return ""
}

// logicalLines splits text at unquoted newlines.
func logicalLines(text string) []string {
	var lines []string
	var current strings.Builder
	single, double, escape := false, false, false
	for _, ch := range text {
		switch {
		case escape:
			escape = false
		case ch == '\\':
			escape = true
		case ch == '\'' && !double:
			single = !single
		case ch == '"' && !single:
			double = !double
		case ch == '\n' && !single && !double:
			lines = append(lines, current.String())
			current.Reset()
			continue
		}
		current.WriteRune(ch)
	}
	if current.Len() > 0 {
		lines = append(lines, current.String())
	}
	return lines
}

func lifecycleTokens(line string) ([]string, error) {
	return shell.SplitPunct(line, ";&|()", true)
}

func control(token string) bool {
	return token != "" && strings.Trim(token, ";&|()") == ""
}

// splitSegments splits tokens on control operators, optionally keeping operators as standalone segments.
func splitSegments(tokens []string, keep bool) [][]string {
	var out [][]string
	var segment []string
	for _, token := range tokens {
		if !control(token) {
			segment = append(segment, token)
			continue
		}
		if len(segment) > 0 {
			out = append(out, segment)
			segment = nil
		}
		if keep {
			out = append(out, []string{token})
		}
	}
	if len(segment) > 0 {
		out = append(out, segment)
	}
	return out
}

// lifecycleSegments splits command into word segments, falling back per physical line on unclosed quotes.
func lifecycleSegments(command string) [][]string {
	var out [][]string
	for _, line := range logicalLines(strings.ReplaceAll(command, "\\\n", "")) {
		tokens, err := lifecycleTokens(line)
		if err == nil {
			out = append(out, splitSegments(tokens, false)...)
			continue
		}
		for _, physical := range strings.Split(line, "\n") {
			if physical == "" {
				continue
			}
			if tokens, err := lifecycleTokens(physical); err == nil {
				out = append(out, splitSegments(tokens, false)...)
			}
		}
	}
	return out
}

// executableName returns the base name of token, or token itself when empty or root.
func executableName(token string) string {
	name := filepath.Base(token)
	if token == "" || token == "." || token == ".." || name == "." || name == string(filepath.Separator) || name == "/" {
		return token
	}
	return name
}

// peel returns the segment index past transparent wrappers and their options/operands.
func peel(segment []string, index int) int {
	for range maxPeels {
		if index >= len(segment) {
			return index
		}
		name := executableName(segment[index])
		if !transparent[name] {
			return index
		}
		values := transparentValues[name]
		for index++; index < len(segment); {
			token := segment[index]
			if token == "--" {
				index++
				break
			}
			if values[token] {
				index += 2
				continue
			}
			if !strings.HasPrefix(token, "-") && !shell.Assigns(token) {
				break
			}
			index++
		}
		for range transparentOperands[name] {
			if index < len(segment) && !strings.HasPrefix(segment[index], "-") {
				index++
			}
		}
	}
	return index
}

// commandIndex returns the index of the first non-assignment token in segment.
func commandIndex(segment []string) (int, bool) {
	for i, token := range segment {
		if !shell.Assigns(token) {
			return i, true
		}
	}
	return 0, false
}

// executedIndex returns the index of the executed command in segment after stripping assignments and wrappers.
func executedIndex(segment []string) (int, bool) {
	index, ok := commandIndex(segment)
	if !ok {
		return 0, false
	}
	if index = peel(segment, index); index < len(segment) {
		return index, true
	}
	return 0, false
}

// ContainsLaunchctlSubmit reports whether command runs launchctl submit or bootstrap.
func ContainsLaunchctlSubmit(command string) bool {
	for _, segment := range lifecycleSegments(command) {
		if index, ok := executedIndex(segment); ok && executableName(segment[index]) == "launchctl" && index+1 < len(segment) {
			if verb := pythonLowerName(segment[index+1]); verb == "submit" || verb == "bootstrap" {
				return true
			}
		}
	}
	return false
}

// maskDataArguments replaces passive data-sink arguments with "arg" unless they contain shell execution markers.
func maskDataArguments(text string) string {
	lines := strings.Split(text, "\n")
	if text != "" && strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	var out []string
	changed := false
	for _, line := range lines {
		if matches(pipeToShell, line) {
			out = append(out, line)
			continue
		}
		tokens, err := lifecycleTokens(line)
		if err != nil {
			out = append(out, line)
			continue
		}
		var rebuilt []string
		for _, segment := range splitSegments(tokens, true) {
			index, ok := commandIndex(segment)
			if ok && shell.DataSinks[filepath.Base(segment[index])] {
				args := segment[index+1:]
				unsafe := slices.ContainsFunc(args, func(arg string) bool {
					return dotArgument.MatchString(arg) || slices.ContainsFunc(unsafeDataMarkers, func(m string) bool { return strings.Contains(arg, m) })
				})
				if !unsafe {
					changed = true
					rebuilt = append(rebuilt, segment[:index+1]...)
					for range args {
						rebuilt = append(rebuilt, "arg")
					}
					continue
				}
			}
			rebuilt = append(rebuilt, segment...)
		}
		out = append(out, strings.Join(rebuilt, " "))
	}
	if !changed {
		return text
	}
	return strings.Join(out, "\n")
}

// lifecycleOutsideData checks lifecycle commands while ignoring matches inside passive data-sink arguments.
func lifecycleOutsideData(text, profile string) bool {
	return ContainsLifecycle(text, profile) && ContainsLifecycle(maskDataArguments(continuation.ReplaceAllString(text, " ")), profile)
}

// directLifecycle checks text directly for lifecycle commands and launchctl submit/bootstrap.
func directLifecycle(text, profile string) bool {
	return lifecycleOutsideData(text, profile) || ContainsLaunchctlSubmit(text)
}

// Script size, recursion depth, and binary sniffing limits.
const (
	maxScriptBytes = 1024 * 1024
	maxScriptDepth = 8
	sniffBytes     = 4096
)

// Resource limits for a single lifecycle walk.
const (
	maxWalkBytes     = maxScriptBytes
	maxWalkLines     = 16384
	maxWalkLineBytes = 64 * 1024
	maxWalkPaths     = 1024
	maxRemoteReads   = 64
)

var (
	shellValueFlags  = strs.Set("-O", "+O", "-o", "+o")
	shellCommandFlag = strs.Set("-c", "--command")
	cloudMarkers     = strs.Set("Mobile Documents", "CloudStorage")
	stringCommands   = map[string][]string{"env": {"-S", "--split-string"}, "su": {"-c", "--command"}, "runuser": {"-c", "--command"}}
	binaryMagics     = [][]byte{[]byte("\x7fELF"), {0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf}, {0xce, 0xfa, 0xed, 0xfe},
		{0xcf, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe}, []byte("MZ"), []byte("!<arch>"), {0x1f, 0x8b}, []byte("PK\x03\x04")}
)

// budget tracks remaining scan capacity and any fail-closed refusal reason during a walk.
type budget struct {
	bytes, lines, paths, remote int
	refusal                     string
	// Heredoc bodies already scanned once for free, since each is a substring of text already charged.
	scanned map[string]bool
	// Bodies that heredocs anywhere in the walk wrote to each path, shared by every depth so a nested payload that runs the path still
	// reads the body its parent wrote.
	written map[string][]string
	// Process id of the running gateway, whose literal kill the walk refuses (0 skips that check).
	pid int
}

func newBudget() *budget {
	return &budget{bytes: maxWalkBytes, lines: maxWalkLines, paths: maxWalkPaths, remote: maxRemoteReads, scanned: map[string]bool{},
		written: map[string][]string{}}
}

// text charges text against the budget and returns false if any limit is exceeded. A written heredoc body is a substring of text
// already charged, so only its first scan is free: one tee body written to many paths is charged again for every further path.
func (b *budget) text(text string, body bool) bool {
	if body && !b.scanned[text] {
		b.scanned[text] = true
		return true
	}
	lines := strings.Count(text, "\n") + 1
	if len(text) > b.bytes || lines > b.lines {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		if utf8Len(line) > maxWalkLineBytes {
			return false
		}
	}
	b.bytes -= len(text)
	b.lines -= lines
	return true
}

func utf8Len(s string) int { return len([]rune(s)) }

// WithinBudget reports whether text fits within a fresh lifecycle scan budget.
func WithinBudget(text string) bool {
	return newBudget().text(text, false)
}

func (b *budget) exhausted(what string, depth int) bool {
	log.Warn().Str("what", what).Int("depth", depth).Msg("lifecycle guard scan budget exhausted, failing closed")
	b.refusal = fmt.Sprintf("scan budget exhausted (%s at depth %d)", what, depth)
	return true
}

func (b *budget) unreadable(path, reason string) bool {
	log.Warn().Str("path", path).Str("reason", reason).Msg("lifecycle guard cannot scan referenced script, failing closed")
	b.refusal = reason
	return true
}

// liveDatabaseReason explains why a live SQLite database or sidecar file cannot be scanned.
func liveDatabaseReason(path string) string {
	return fmt.Sprintf("`%s` is open in this process as a live database, and reading it could drop that connection's locks", path)
}

// cloudPath reports whether path is inside a macOS FileProvider directory where reading cloud-only files can hang.
func cloudPath(path string) bool {
	inside := func(p string) bool {
		parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
		for i := 1; i < len(parts); i++ {
			if parts[i-1] == "Library" && cloudMarkers[parts[i]] {
				return true
			}
		}
		return false
	}
	return inside(path) || strings.IndexByte(path, 0) < 0 && inside(fsx.Resolved(path))
}

// candidate resolves word relative to cwd (leaving it relative if cwd is empty) and returns false on empty or NUL-containing input.
func candidate(word, cwd string) (string, bool) {
	if word == "" || strings.IndexByte(word, 0) >= 0 {
		return "", false
	}
	path := fsx.ExpandHome(word)
	// Resolve relative paths only against the session's cwd, never the server process directory.
	if filepath.IsAbs(path) || cwd == "" {
		return path, true
	}
	return filepath.Join(cwd, path), true
}

// scriptsAt returns script paths executed by the command at segment[index] (via source/., shell operand, or direct path).
func scriptsAt(segment []string, index int, cwd string) []string {
	if index >= len(segment) {
		return nil
	}
	executable := segment[index]
	name := executableName(executable)
	add := func(word string) []string {
		if p, ok := candidate(word, cwd); ok {
			return []string{p}
		}
		return nil
	}
	switch {
	case name == "." || name == "source":
		if len(segment) > index+1 {
			return add(segment[index+1])
		}
		return nil
	case shell.Shells[name]:
		args := segment[index+1:]
		i := 0
		for i < len(args) {
			arg := args[i]
			if arg == "--" {
				i++
				break
			}
			if shellCommandFlag[arg] {
				break
			}
			if shellValueFlags[arg] {
				i += 2
				continue
			}
			if !strings.HasPrefix(arg, "-") {
				break
			}
			i++
		}
		if i < len(args) && !shellCommandFlag[args[i]] {
			return add(args[i])
		}
		return nil
	case strings.Trim(executable, "/") != "" && (strings.Contains(executable, "/") || strings.HasSuffix(executable, ".sh") ||
		strings.HasSuffix(executable, ".bash") || strings.HasSuffix(executable, ".zsh")):
		return add(executable)
	}
	return nil
}

// referencedScripts returns script paths referenced directly or behind wrapper commands.
func referencedScripts(command, cwd string) []string {
	var out []string
	for _, segment := range lifecycleSegments(command) {
		index, ok := commandIndex(segment)
		if !ok {
			continue
		}
		out = append(out, scriptsAt(segment, index, cwd)...)
		if peeled := peel(segment, index); peeled != index {
			out = append(out, scriptsAt(segment, peeled, cwd)...)
		}
	}
	return out
}

// shellPayloads extracts inline command strings passed to shell -c, su -c, runuser -c, or env -S.
func shellPayloads(command string) []string {
	var out []string
	for _, segment := range lifecycleSegments(command) {
		index, ok := commandIndex(segment)
		if !ok {
			continue
		}
		for _, option := range stringCommands[executableName(segment[index])] {
			for i := index + 1; i < len(segment); i++ {
				if segment[i] == option && i+1 < len(segment) {
					out = append(out, segment[i+1])
				} else if value, ok := strings.CutPrefix(segment[i], option+"="); ok {
					out = append(out, value)
				}
			}
		}
		if index, ok = executedIndex(segment); !ok || !shell.Shells[executableName(segment[index])] {
			continue
		}
		args := segment[index+1:]
		for i := 0; i+1 < len(args); i++ {
			if shellCommandFlag[args[i]] {
				out = append(out, args[i+1])
				break
			}
		}
	}
	return out
}

// binary reports whether data begins with a known executable/archive magic header (shebangs are treated as scripts).
func binary(data []byte) bool {
	if bytes.HasPrefix(data, []byte("#!")) {
		return false
	}
	return slices.ContainsFunc(binaryMagics, func(magic []byte) bool { return bytes.HasPrefix(data, magic) })
}

// readScript reads a regular script file up to limit bytes, returning its text, whether it was present, and any fail-closed refusal
// reason. Directories and compiled binaries are ignored while devices, live databases, oversized files, and cloud paths fail closed.
func readScript(path string, limit int) (string, bool, string) {
	limit = min(max(limit, 0), maxScriptBytes)
	if cloudPath(path) {
		return "", false, fmt.Sprintf("`%s` is in a cloud-synced directory (iCloud Drive / ~/Library/CloudStorage) that cannot be safely opened", path)
	}
	if strings.IndexByte(path, 0) >= 0 {
		return "", false, ""
	}
	if heldOpen(path) {
		return "", false, liveDatabaseReason(path)
	}
	// An empty script runs nothing, and an empty file may be a database SQLite is creating, so it is not opened.
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
		return "", true, ""
	}
	f, done, err := openScript(path)
	if err != nil {
		return "", false, ""
	}
	// Reads go through ReadAt, since a descriptor kept for a database file is shared by every scan of that file.
	var head []byte
	defer func() { done(head) }()
	st, err := f.Stat()
	if err != nil {
		return "", false, ""
	}
	if !st.Mode().IsRegular() {
		if st.IsDir() {
			return "", false, ""
		}
		return "", false, fmt.Sprintf("`%s` is not a regular file", path)
	}
	buf := make([]byte, sniffBytes)
	n, err := f.ReadAt(buf, 0)
	if err != nil && n == 0 && !errors.Is(err, io.EOF) {
		return "", false, ""
	}
	data := buf[:n]
	head = data
	if binary(data) {
		return "", false, ""
	}
	if st.Size() > int64(limit) {
		return "", false, fmt.Sprintf("`%s` exceeds the scan limit (%d bytes) or remaining budget", path, maxScriptBytes)
	}
	rest, _ := io.ReadAll(io.NewSectionReader(f, int64(n), int64(limit+1-n)))
	if data = append(data, rest...); len(data) > limit {
		return "", false, fmt.Sprintf("`%s` exceeds the scan limit (%d bytes) or remaining budget", path, maxScriptBytes)
	}
	return terminal.Decode(bytes.ReplaceAll(data, []byte{0}, nil)), true, ""
}

// walk recursively inspects command, inline payloads, and referenced scripts for gateway lifecycle operations. A heredoc body written
// to a path stands for that script when a later command runs the path, since the file does not exist yet when the guard reads it.
// body marks command as such a body, whose first scan is free.
func (b *budget) walk(command, cwd, profile string, depth int, visited map[string]bool, read func(string) (string, bool), runs, body bool) bool {
	if !b.text(command, body) {
		return runs && b.exhausted("text", depth)
	}
	// Collected before the PID check, so a kill payload it rescans resolves a written path to its body.
	b.collectWritten(command, cwd)
	recurse := func(text, dir string, runs, body bool) bool {
		return b.walk(text, dir, profile, depth+1, visited, read, runs, body)
	}
	if directLifecycle(command, profile) ||
		runs && b.pid > 0 && targetsPID(command, b.pid, depth, func(text string) bool { return recurse(text, cwd, true, false) }) {
		return true
	}
	if depth >= maxScriptDepth {
		return runs
	}
	plain := terminal.StripInertHeredocs(command)
	for _, payload := range shellPayloads(plain) {
		if recurse(payload, cwd, runs, false) {
			return true
		}
	}
	type script struct {
		path string
		runs bool
	}
	var scripts []script
	for _, p := range referencedScripts(plain, cwd) {
		scripts = append(scripts, script{p, runs})
	}
	if plain != command {
		for _, p := range referencedScripts(command, cwd) {
			scripts = append(scripts, script{p, false})
		}
	}
	for _, s := range scripts {
		if bodies := b.written[writtenKey(s.path, cwd)]; len(bodies) > 0 {
			delete(b.written, writtenKey(s.path, cwd))
			if b.scanWritten(bodies, recurse, cwd, s.runs) {
				return true
			}
		}
		// Relative paths without a known cwd must be fetched via the remote backend.
		unanchored := cwd == "" && !filepath.IsAbs(s.path)
		if cloudPath(s.path) {
			if s.runs {
				return b.unreadable(s.path, fmt.Sprintf("`%s` is in a cloud-synced directory (iCloud Drive / ~/Library/CloudStorage) that cannot be safely opened", s.path))
			}
			continue
		}
		resolved := s.path
		if !unanchored && strings.IndexByte(resolved, 0) < 0 {
			resolved = fsx.Resolved(resolved)
		}
		if visited[resolved] {
			continue
		}
		if b.paths <= 0 {
			if s.runs {
				return b.exhausted("paths", depth)
			}
			break
		}
		b.paths--
		visited[resolved] = true
		text, present, reason := "", false, ""
		if !unanchored {
			text, present, reason = readScript(s.path, b.bytes)
		}
		if reason != "" {
			if s.runs {
				return b.unreadable(s.path, reason)
			}
			continue
		}
		if !present && read != nil {
			if b.remote <= 0 {
				if s.runs {
					return b.exhausted("remote reads", depth)
				}
				break
			}
			b.remote--
			remote, ok := read(s.path)
			switch {
			case !ok || remote == "" || strings.IndexByte(remote, 0) >= 0:
				text, present = "", false
			case len(remote) > min(max(b.bytes, 0), maxScriptBytes):
				if s.runs {
					return b.unreadable(s.path, fmt.Sprintf("`%s` from the backend exceeds the scan limit (%d bytes) or remaining budget", s.path, maxScriptBytes))
				}
				continue
			default:
				text, present = remote, true
			}
		}
		if !present && unanchored && read == nil && s.runs {
			return b.unreadable(s.path, fmt.Sprintf("`%s` is a relative path without a known working directory", s.path))
		}
		if !present || text == "" {
			continue
		}
		dir := cwd
		if filepath.IsAbs(resolved) {
			dir = filepath.Dir(resolved)
		}
		if recurse(text, dir, s.runs, false) {
			return true
		}
	}
	return false
}

// collectWritten records every heredoc body command writes to a path. Every body is kept, not the last: the script may run between two
// writes (an overwrite after a run) or hold several appended bodies.
func (b *budget) collectWritten(command, cwd string) {
	for unit, body := range terminal.HeredocWrites(command) {
		for _, target := range writeTargets(unit) {
			if path, ok := candidate(target, cwd); ok {
				key := writtenKey(path, cwd)
				if !slices.Contains(b.written[key], body) {
					b.written[key] = append(b.written[key], body)
				}
			}
		}
	}
}

// scanWritten scans the bodies written to one run path. Each body is one possible file version, and their concatenation is the file
// appends build; joined overwrites could form a masked heredoc around a command the file really runs, so the join is scanned too and,
// being new text, charged like any other.
func (b *budget) scanWritten(bodies []string, recurse func(text, dir string, runs, body bool) bool, cwd string, runs bool) bool {
	var unique []string
	for _, body := range bodies {
		if body != "" && !slices.Contains(unique, body) {
			unique = append(unique, body)
		}
	}
	for _, body := range unique {
		if recurse(body, cwd, runs, true) {
			return true
		}
	}
	return len(unique) > 1 && recurse(strings.Join(unique, ""), cwd, runs, false)
}

// writtenKey is the lookup key of a script path: resolved when it is anchored, as given when it is relative without a known cwd.
func writtenKey(path, cwd string) string {
	if cwd == "" && !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return path
	}
	return fsx.Resolved(path)
}

// Redirections that send a heredoc command's output to a file.
var fileRedirects = strs.Set(">", ">>", ">|", "&>", "&>>")

// writeTargets returns the paths a cat or tee heredoc command line writes its body to (cat > P <<'EOF', cat <<'EOF' | tee -a P).
// Redirect operators tokenize apart from words, so attached spellings (cat >P<<'EOF', cat <<'EOF'>P) yield P too.
func writeTargets(unit string) []string {
	tokens, err := shell.SplitPunct(unit, ";&|()<>", true)
	if err != nil {
		return nil
	}
	var out []string
	for _, segment := range splitSegments(tokens, false) {
		index, ok := executedIndex(segment)
		if !ok {
			continue
		}
		name := executableName(segment[index])
		if name != "cat" && name != "tee" {
			continue
		}
		operator := ""
		for _, token := range segment[index+1:] {
			switch {
			case operator != "":
				if fileRedirects[operator] {
					out = append(out, token)
				}
				operator = ""
			case strings.Trim(token, "<>|&") == "":
				operator = token
			case name == "tee" && !strings.HasPrefix(token, "-"):
				out = append(out, token)
			}
		}
	}
	return out
}

// Cloud reports whether path lies on a cloud-synced FileProvider path (iCloud Drive, ~/Library/CloudStorage), which the guard never
// opens because an evicted placeholder can hang the read.
func Cloud(path string) bool { return cloudPath(path) }

// ScanJob reports whether a scheduled job's prompt or script stops or restarts the gateway for profile, scanning the prompt and the
// script text together so a command cannot slip through split across the two. script is the job script's resolved path, or "".
// A Python script runs through its interpreter, never a shell, so only the direct scan applies to it (the shell reference walk is a
// false-positive source on Python), charged against the walk budget. An unscannable script fails closed with a refusal reason.
func ScanJob(prompt, script, profile string) (unsafe bool, refusal string) {
	combined := prompt
	if script != "" {
		text, present, reason := readScript(script, maxScriptBytes)
		if reason != "" {
			return true, reason
		}
		if present && text != "" {
			combined += "\n" + text
		}
		if strings.EqualFold(filepath.Ext(script), ".py") {
			b := newBudget()
			if !b.text(combined, false) {
				b.exhausted("text", 0)
				return true, b.refusal
			}
			return lifecycleOutsideData(combined, profile), ""
		}
		return ScanLifecycle(combined, filepath.Dir(script), profile, 0, nil)
	}
	return ScanLifecycle(combined, "", profile, 0, nil)
}

// ScanLifecycle reports whether command or any script it invokes stops or restarts the gateway for profile.
// read fetches scripts via the session backend when unavailable locally, and refusal explains any fail-closed block. pid is the
// gateway's own process id when the command runs in this process's PID namespace, so an executed kill naming it literally is refused
// too, or 0 when it runs elsewhere (a sandbox or remote machine has its own process table) or later (a scheduled job).
func ScanLifecycle(command, cwd, profile string, pid int, read func(string) (string, bool)) (unsafe bool, refusal string) {
	b := newBudget()
	b.pid = pid
	defer func() {
		if p := recover(); p != nil {
			log.Warn().Str("panic", fmt.Sprint(p)).Msg("lifecycle guard referenced-script walk failed, falling back to direct-scan verdict")
			unsafe, refusal = directLifecycle(command, profile) || pid > 0 && targetsPID(command, pid, 0, nil), ""
		}
	}()
	if b.walk(command, cwd, profile, 0, map[string]bool{}, read, true, false) {
		return true, b.refusal
	}
	return false, ""
}
