package detect

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Self-repo guard blocking Windows git commands that rewrite icebath's own live checkout while files are locked.

var (
	worktreeMutations = strs.Set("checkout", "switch", "rebase", "merge", "pull", "restore", "clean", "cherry-pick", "revert", "bisect")
	worktreeTargets   = strs.Set("move", "remove")
	stashSafe         = strs.Set("list", "show", "create", "store", "drop", "clear")
	resetModes        = strs.Set("--hard", "--merge", "--keep")
	gitBuiltins       = strs.Set("add", "am", "apply", "blame", "branch", "bundle", "cat-file", "clean", "clone", "commit", "config", "describe", "diff",
		"fetch", "format-patch", "grep", "help", "init", "log", "ls-files", "ls-remote", "ls-tree", "maintenance", "merge-base", "mv", "notes", "push",
		"range-diff", "reflog", "remote", "repack", "replace", "reset", "restore", "rev-list", "rev-parse", "rm", "shortlog", "show", "show-ref",
		"stash", "status", "submodule", "tag", "worktree")
	resetHard = regexp.MustCompile(`^--h(?:a(?:r(?:d)?)?)?$`)
	noOptions = map[string]bool{}
	// Global git options that take the following word as their value.
	gitTakesValue = strs.Set(gitValueOptions...)
)

// WrapperOptions maps wrapper commands to options that consume a separate argument.
var WrapperOptions = map[string]map[string]bool{
	"sudo": strs.Set("-C", "--chdir", "-c", "--close-from", "-g", "--group", "-h", "--host", "-p", "--prompt", "-R", "--chroot", "-T",
		"--command-timeout", "-u", "--user"),
	"env":     strs.Set("-a", "--argv0", "-C", "--chdir", "-S", "--split-string", "-u", "--unset"),
	"command": noOptions, "builtin": noOptions, "nohup": noOptions, "setsid": noOptions,
	"exec": strs.Set("-a"), "nice": strs.Set("-n", "--adjustment"), "time": strs.Set("-f", "--format", "-o", "--output"),
}

// Maximum recursion depth when resolving git aliases and nested scripts.
const maxRepoDepth = 4

// sourceRoot returns the repository root for this build if a .git directory exists there.
func sourceRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return ""
	}
	root := ""
	if filepath.IsAbs(file) {
		// Resolve four levels up from internal/approvals/detect.
		root = fsx.Resolved(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(file)))))
	} else {
		root = trimmedRoot(filepath.ToSlash(file))
	}
	if root == "" {
		return ""
	}
	if !fsx.Exists(filepath.Join(root, ".git")) {
		return ""
	}
	return root
}

// trimmedRoot locates the checkout root for -trimpath builds by walking up from the binary or working directory to a matching go.mod.
func trimmedRoot(file string) string {
	var starts []string
	if exe, err := os.Executable(); err == nil {
		exe = fsx.Resolved(exe)
		starts = append(starts, filepath.Dir(exe))
		for dir := filepath.Dir(exe); filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
			if strings.HasPrefix(filepath.Base(dir), "go-build") {
				if wd, err := os.Getwd(); err == nil {
					starts = append(starts, wd)
				}
				break
			}
		}
	}
	for _, start := range starts {
		dir := fsx.Resolved(start)
		for {
			if module := modulePath(filepath.Join(dir, "go.mod")); module != "" && strings.HasPrefix(file, module+"/") {
				if fsx.IsFile(filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(file, module+"/")))) {
					return dir
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return ""
}

// modulePath returns the declared module path from a go.mod file, or empty on error.
func modulePath(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "//")
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "module" {
			if unquoted, err := strconv.Unquote(fields[1]); err == nil {
				return unquoted
			}
			return fields[1]
		}
	}
	return ""
}

func repoResolve(p, base string) string {
	joined := fsx.ExpandHome(p)
	if !filepath.IsAbs(joined) {
		joined = filepath.Join(base, joined)
	}
	return fsx.Resolved(joined)
}

// samePath reports whether resolved paths a and b refer to the same directory.
func samePath(a, b string) bool {
	rel, err := filepath.Rel(b, a)
	return err == nil && rel == "."
}

// repoProgram returns the lowercased executable basename without .exe.
func repoProgram(value string) string {
	return pythonLowerName(strings.TrimSuffix(filepath.Base(strings.ReplaceAll(value, `\`, "/")), ".exe"))
}

// wordsAt reads up to 64 deobfuscated words of the simple command at start, stopping at newlines, comments, or fd redirections.
func wordsAt(l shell.Lexer, command string, start int) []string {
	var words []string
	cursor := start
	for range 64 {
		wordStart, wordEnd, raw := l.ReadWord(command, cursor)
		if wordStart == wordEnd || len(words) > 0 && strings.Contains(command[cursor:wordStart], "\n") || shell.CommentAt(command, wordStart) ||
			strs.Digits(raw) && wordEnd < len(command) && (command[wordEnd] == '<' || command[wordEnd] == '>') {
			break
		}
		words = append(words, l.Deobfuscate(raw))
		cursor = wordEnd
	}
	return words
}

// skipOptions returns the index of the first operand from start, ending options at --.
func skipOptions(words []string, start int, withArg map[string]bool) int {
	i := start
	for i < len(words) && strings.HasPrefix(words[i], "-") && words[i] != "-" {
		if words[i] == "--" {
			return i + 1
		}
		if !strings.Contains(words[i], "=") && withArg[words[i]] {
			i += 2
		} else {
			i++
		}
	}
	return i
}

// commandParts splits leading env assignments and wrappers from the command word and its arguments.
func commandParts(words []string) (map[string]string, string, []string, bool) {
	env := map[string]string{}
	for i := 0; i < len(words); {
		if shell.Assigns(words[i]) {
			name, value, _ := strings.Cut(words[i], "=")
			env[name] = value
			i++
			continue
		}
		program := repoProgram(words[i])
		options, wrapper := WrapperOptions[program]
		if !wrapper {
			return env, words[i], words[i+1:], true
		}
		// command -v / -V only inspects the name without executing anything.
		if program == "command" && i+1 < len(words) && (words[i+1] == "-v" || words[i+1] == "-V") {
			break
		}
		i = skipOptions(words, i+1, options)
	}
	return env, "", nil, false
}

func scopeKey(openers []int) string {
	parts := make([]string, len(openers))
	for i, o := range openers {
		parts[i] = strconv.Itoa(o)
	}
	return strings.Join(parts, ",")
}

// scopes maps each command start offset to its enclosing substitution/subshell opener offsets.
func scopes(command string, starts []int) map[int][]int {
	type level struct {
		kind   string
		opener int
		quote  byte
	}
	levels := []*level{{kind: "root", opener: -1}}
	out := map[int][]int{}
	ordered := slices.Clone(starts)
	sort.Ints(ordered)
	ordered = slices.Compact(ordered)
	cursor := 0
	for _, start := range ordered {
		for ; cursor < start; cursor++ {
			top := levels[len(levels)-1]
			quote, char := top.quote, command[cursor]
			closes := quote == 0 && len(levels) > 1
			switch {
			case quote != 0 && char == quote:
				top.quote = 0
			case quote == '\'':
			case char == '\\' && cursor+1 < start:
				cursor++
			case quote == 0 && (char == '\'' || char == '"'):
				top.quote = char
			case strings.HasPrefix(command[cursor:], "$("):
				levels = append(levels, &level{kind: "$(", opener: cursor})
				cursor++
			case quote == 0 && char == '(':
				levels = append(levels, &level{kind: "(", opener: cursor})
			case char == ')' && closes && (top.kind == "(" || top.kind == "$(") || char == '`' && closes && top.kind == "`":
				levels = levels[:len(levels)-1]
			case char == '`':
				levels = append(levels, &level{kind: "`", opener: cursor})
			}
		}
		key := make([]int, 0, len(levels)-1)
		for _, open := range levels[1:] {
			key = append(key, open.opener)
		}
		out[start] = key
	}
	return out
}

// operatorBefore returns the control operator or newline immediately preceding start.
func operatorBefore(command string, start int) string {
	head := strings.TrimRightFunc(command[:start], strs.Space)
	for _, n := range []int{2, 1} {
		if len(head) >= n {
			switch tail := head[len(head)-n:]; tail {
			case "&&", "||", ";", "|", "&", "(", "{":
				return tail
			}
		}
	}
	if strings.Contains(command[len(head):start], "\n") {
		return "\n"
	}
	return ""
}

// cdTarget returns the resolved target directory for a cd or pushd command if it exists.
func cdTarget(executable string, args []string, cwd string) string {
	if name := repoProgram(executable); name != "cd" && name != "pushd" {
		return ""
	}
	i := skipOptions(args, 0, noOptions)
	if i >= len(args) || args[i] == "-" {
		return ""
	}
	target := repoResolve(args[i], cwd)
	if fsx.IsDir(target) {
		return target
	}
	return ""
}

// shellScript extracts the inline -c script argument and reports whether one was present.
func shellScript(args []string) (string, bool) {
	if found, payload, has := bashExecPayload(args); found {
		return payload, has
	}
	for i, arg := range args {
		if arg == "--" || !strings.HasPrefix(arg, "-") {
			return "", false
		}
		if strings.Contains(arg[1:], "c") {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
	}
	return "", false
}

// readsStdin reports whether words invoke an interactive/stdin shell with no -c script or script file operand.
func readsStdin(words []string) bool {
	_, executable, args, ok := commandParts(words)
	if !ok || !shell.Shells[repoProgram(executable)] {
		return false
	}
	if _, has := shellScript(args); has {
		return false
	}
	return !slices.ContainsFunc(args, func(arg string) bool { return arg != "" && !strings.HasPrefix(arg, "-") })
}

// groupBrace reports whether the brace at index is a standalone command-group delimiter.
func groupBrace(masked string, index int) bool {
	before, after := ' ', ' '
	if index > 0 {
		before, _ = utf8.DecodeLastRuneInString(masked[:index])
	}
	if index+1 < len(masked) {
		after, _ = utf8.DecodeRuneInString(masked[index+1:])
	}
	return (strs.Space(before) || strings.ContainsRune("(;&|", before)) && (strs.Space(after) || strings.ContainsRune(";)|&", after))
}

// pipelineEnd returns the end offset of the pipeline containing the heredoc opener.
func pipelineEnd(l shell.Lexer, masked string, opener int) int {
	depth, level, levelSet, afterPipe, backtick := 0, -1, false, false, false
	for st := range l.Scan(masked, 0, -1, shell.Options{Comments: true}) {
		if !levelSet && st.I >= opener {
			level, levelSet = depth, true
		}
		if st.Kind == shell.Comment {
			continue
		}
		if st.Kind != shell.Char || st.Quote != 0 {
			afterPipe = false
			continue
		}
		char, _ := utf8.DecodeRuneInString(masked[st.I:])
		if strs.Space(char) {
			if char == '\n' && levelSet && level == 0 && depth == 0 && !afterPipe {
				return st.I
			}
			continue
		}
		if char == ';' || char == '&' || char == '|' {
			// 2>&1, >&2, and &>file are redirections rather than background operators.
			if char == '&' && (st.I > 0 && (masked[st.I-1] == '<' || masked[st.I-1] == '>') || strings.HasPrefix(masked[st.I:], "&>")) {
				continue
			}
			if char == '|' && !strings.HasPrefix(masked[st.I:], "||") {
				afterPipe = true
			} else if levelSet && level == 0 && depth == 0 && (st.I == 0 || masked[st.I-1] != '|') {
				return st.I
			}
			continue
		}
		afterPipe = false
		switch {
		case char == '`':
			if backtick {
				depth--
			} else {
				depth++
			}
			backtick = !backtick
		case char == '(' || char == '{' && groupBrace(masked, st.I):
			depth++
		case char == ')' || char == '}' && groupBrace(masked, st.I):
			depth--
			if levelSet && depth < level {
				if rest := strings.TrimLeft(masked[st.J:], " \t"); !strings.HasPrefix(rest, "|") || strings.HasPrefix(rest, "||") {
					return st.I
				}
				level = depth
			}
		}
	}
	return len(masked)
}

// heredocRuns reports whether a stdin-reading shell executes the heredoc at opener directly or downstream in its pipeline.
func heredocRuns(l shell.Lexer, masked string, starts []int, scoped map[int][]int, opener int) bool {
	scope := scoped[opener]
	owner := -1
	for _, start := range starts {
		if start <= opener && slices.Equal(scoped[start], scope) && start > owner {
			owner = start
		}
	}
	end := pipelineEnd(l, masked, opener)
	var candidates []int
	if owner >= 0 {
		candidates = append(candidates, owner)
	}
	for _, start := range starts {
		if opener < start && start < end {
			candidates = append(candidates, start)
		}
	}
	return slices.ContainsFunc(candidates, func(start int) bool { return readsStdin(wordsAt(l, masked, start)) })
}

// repoHeredoc describes a heredoc opener and its body lines.
type repoHeredoc struct {
	delimiter string
	tabs      bool
	opener    int
	body      []string
}

// heredocsOn extracts all heredocs opened on line.
func heredocsOn(line string) []*repoHeredoc {
	var out []*repoHeredoc
	var quote byte
	for i := 0; i < len(line); {
		char := line[i]
		if quote != 0 {
			if char == '\\' && quote == '"' && i+1 < len(line) {
				i++
			} else if char == quote {
				quote = 0
			}
		} else if char == '\'' || char == '"' {
			quote = char
		}
		if quote != 0 || !strings.HasPrefix(line[i:], "<<") || strings.HasPrefix(line[i:], "<<<") {
			i++
			continue
		}
		end, tabs, delimiter, ok := heredocOpener(line[i:])
		// Stop scanning this line if a quoted delimiter is unclosed.
		if !ok {
			break
		}
		start := i
		i += end
		if delimiter != "" {
			out = append(out, &repoHeredoc{delimiter: delimiter, tabs: tabs, opener: start})
		}
	}
	return out
}

// heredocOpener parses a << heredoc opener at the start of rest with backtracking regex parity.
func heredocOpener(rest string) (end int, tabs bool, delimiter string, ok bool) {
	if len(rest) > 2 && rest[2] == '-' {
		if end, delimiter, ok := heredocWord(rest, 3); ok {
			return end, true, delimiter, true
		}
	}
	end, delimiter, ok = heredocWord(rest, 2)
	return end, false, delimiter, ok
}

// heredocWord parses a quoted or bare heredoc delimiter after optional spaces/tabs from start.
func heredocWord(rest string, start int) (int, string, bool) {
	at := start
	for at < len(rest) && (rest[at] == ' ' || rest[at] == '\t') {
		at++
	}
	if at < len(rest) && (rest[at] == '\'' || rest[at] == '"') {
		line := rest[at+1:]
		if newline := strings.IndexByte(line, '\n'); newline >= 0 {
			line = line[:newline]
		}
		if k := strings.IndexByte(line, rest[at]); k >= 0 {
			return at + 1 + k + 1, rest[at+1 : at+1+k], true
		}
		if at == start {
			return 0, "", false
		}
		return at - 1, "", true
	}
	end := at
	for end < len(rest) {
		c, size := utf8.DecodeRuneInString(rest[end:])
		if strs.Space(c) || strings.ContainsRune(";|&<>", c) {
			break
		}
		end += size
	}
	return end, rest[at:end], true
}

// physicalLines splits command into lines with their endings preserved, matching Python str.splitlines boundaries.
func physicalLines(command string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(command); {
		c, size := utf8.DecodeRuneInString(command[i:])
		end := i + size
		switch c {
		case '\r':
			if end < len(command) && command[end] == '\n' {
				end++
			}
			lines = append(lines, command[start:end])
			start = end
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, command[start:end])
			start = end
		}
		i = end
	}
	if start < len(command) {
		lines = append(lines, command[start:])
	}
	return lines
}

// joinContinued merges backslash-continued physical lines while blanking the join bytes to preserve offsets.
func joinContinued(lines []string, index int) (string, int) {
	line := lines[index]
	for index++; index < len(lines); index++ {
		text := strings.TrimRight(line, "\r\n")
		newline := line[len(text):]
		if newline == "" || (len(text)-len(strings.TrimRight(text, `\`)))%2 == 0 {
			break
		}
		line = text[:len(text)-1] + strings.Repeat(" ", 1+len(newline)) + lines[index]
	}
	return line, index
}

// blanked replaces every byte on line except \r and \n with a space to preserve offsets.
func blanked(line string) string {
	out := []byte(line)
	for i, c := range out {
		if c != '\r' && c != '\n' {
			out[i] = ' '
		}
	}
	return string(out)
}

// maskHeredocs replaces heredoc bodies in command with spaces and returns the extracted heredocs.
func maskHeredocs(command string) (string, []*repoHeredoc) {
	var out strings.Builder
	offset := 0
	var pending, finished []*repoHeredoc
	lines := physicalLines(command)
	for index := 0; index < len(lines); {
		if len(pending) == 0 {
			line, next := joinContinued(lines, index)
			index = next
			for _, h := range heredocsOn(line) {
				h.opener += offset
				pending = append(pending, h)
			}
			out.WriteString(line)
			offset += len(line)
			continue
		}
		line := lines[index]
		index++
		current := pending[0]
		compare := strings.TrimRight(line, "\r\n")
		if current.tabs {
			compare = strings.TrimLeft(compare, "\t")
		}
		if compare == current.delimiter {
			finished = append(finished, current)
			pending = pending[1:]
		} else {
			current.body = append(current.body, line)
		}
		out.WriteString(blanked(line))
		offset += len(line)
	}
	return out.String(), append(finished, pending...)
}

// gitTarget extracts the resolved working tree, subcommand, remaining args, and inline -c aliases.
func gitTarget(args []string, dir string, env map[string]string) (string, string, []string, map[string]string) {
	target, workTree := dir, ""
	aliases := map[string]string{}
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "-") {
			break
		}
		option, value, has := "", "", false
		if gitTakesValue[arg] {
			option = arg
			if i+1 < len(args) {
				value, has = args[i+1], true
			}
			i += 2
		} else {
			for _, o := range []string{"-C", "--work-tree=", "-c"} {
				if strings.HasPrefix(arg, o) && len(arg) > len(o) {
					option, value, has = o, arg[len(o):], true
					break
				}
			}
			i++
		}
		switch {
		case option == "-C" && has:
			target = repoResolve(value, target)
		case strings.HasPrefix(option, "--work-tree") && has:
			workTree = value
		case option == "-c" && has:
			if key, alias, ok := strings.Cut(value, "="); ok && strings.HasPrefix(pythonLowerName(key), "alias.") {
				aliases[pythonLowerName(key[6:])] = alias
			}
		}
	}
	if explicit := cmp.Or(workTree, env["GIT_WORK_TREE"]); explicit != "" {
		target = repoResolve(explicit, target)
	}
	if i < len(args) {
		return target, pythonLowerName(args[i]), args[i+1:], aliases
	}
	return target, "", nil, aliases
}

// hasFlag reports whether args contains long or short flag letter.
func hasFlag(args []string, long, letter string, shortOnly bool) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		return arg == long || strings.HasPrefix(arg, "-") && strings.Contains(arg[1:], letter) && !(shortOnly && strings.HasPrefix(arg, "--"))
	})
}

// rewritesTree reports whether the git subcommand and args modify the working tree.
func rewritesTree(subcommand string, args []string) bool {
	switch subcommand {
	case "reset":
		return slices.ContainsFunc(args, func(arg string) bool { return resetModes[arg] || resetHard.MatchString(arg) })
	case "stash":
		action := "push"
		if i := slices.IndexFunc(args, func(arg string) bool { return !strings.HasPrefix(arg, "-") }); i >= 0 {
			action = args[i]
		}
		return !stashSafe[action]
	case "clean":
		return !hasFlag(args, "--dry-run", "n", true)
	case "restore":
		return hasFlag(args, "--worktree", "W", false) || !hasFlag(args, "--staged", "S", false)
	}
	return worktreeMutations[subcommand]
}

// gitWorktree checks whether git worktree remove or move targets root from any directory.
func gitWorktree(args []string, cwd, root string) string {
	at := skipOptions(args, 0, noOptions)
	action := ""
	if at < len(args) {
		action = pythonLowerName(args[at])
	}
	target := skipOptions(args, at+1, noOptions)
	if worktreeTargets[action] && target < len(args) && samePath(repoResolve(args[target], cwd), root) {
		return "git worktree " + action
	}
	return ""
}

// gitAlias resolves a configured git alias in target using the session environment overlaid with command env vars.
func gitAlias(executable, target, alias string, env map[string]string, session func() map[string]string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	variables := map[string]string{}
	maps.Copy(variables, session())
	maps.Copy(variables, env)
	cmd := exec.CommandContext(ctx, packages.Lookup(executable, variables), "-C", target, "config", "--get", "alias."+alias)
	cmd.Env = proc.Environ(variables)
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimFunc(strings.ToValidUTF8(string(out), string(utf8.RuneError)), strs.Space)
}

func inspectGit(l shell.Lexer, executable string, args []string, dir string, env map[string]string, root string, depth int,
	session func() map[string]string) string {
	target, subcommand, rest, aliases := gitTarget(args, dir, env)
	switch {
	case subcommand == "":
		return ""
	// worktree takes its target path as an operand, regardless of current directory.
	case subcommand == "worktree":
		return gitWorktree(rest, target, root)
	case !fsx.Within(target, root):
		return ""
	case rewritesTree(subcommand, rest):
		return "git " + subcommand
	case gitBuiltins[subcommand] || depth >= maxRepoDepth:
		return ""
	}
	alias, ok := aliases[subcommand]
	if !ok {
		alias = gitAlias(executable, target, subcommand, env, session)
	}
	if alias == "" {
		return ""
	}
	if script, shellAlias := strings.CutPrefix(alias, "!"); shellAlias {
		return findRewrite(l, script, target, root, depth+1, session)
	}
	words, err := shell.SplitPunct(alias, "", false)
	if err != nil {
		return ""
	}
	return inspectGit(l, executable, append(words, rest...), target, map[string]string{}, root, depth+1, session)
}

func inspectGitHub(_ shell.Lexer, executable string, args []string, dir string, _ map[string]string, root string, _ int,
	_ func() map[string]string) string {
	if !fsx.Within(dir, root) {
		return ""
	}
	if i := skipOptions(args, 0, strs.Set("-R", "--repo", "--hostname")); i+1 < len(args) && args[i] == "pr" && args[i+1] == "checkout" {
		return repoProgram(executable) + " pr checkout"
	}
	return ""
}

func inspectShell(l shell.Lexer, _ string, args []string, dir string, _ map[string]string, root string, depth int,
	session func() map[string]string) string {
	if script, _ := shellScript(args); script != "" {
		return findRewrite(l, script, dir, root, depth+1, session)
	}
	return ""
}

// inspector inspects a single command invocation and returns the rewriting operation name, or empty if safe.
type inspector func(l shell.Lexer, executable string, args []string, dir string, env map[string]string, root string, depth int,
	session func() map[string]string) string

func inspectorOf(name string) inspector {
	switch {
	case name == "git":
		return inspectGit
	case name == "gh" || name == "hub":
		return inspectGitHub
	case shell.Shells[name]:
		return inspectShell
	}
	return nil
}

// findRewrite returns the first operation in command that rewrites root, or empty if none does.
func findRewrite(l shell.Lexer, command, cwd, root string, depth int, session func() map[string]string) string {
	if depth > maxRepoDepth {
		return ""
	}
	masked, heredocs := maskHeredocs(command)
	starts := slices.Compact(slices.Sorted(l.Starts(masked)))
	keyed := slices.Clone(starts)
	for _, h := range heredocs {
		keyed = append(keyed, h.opener)
	}
	scoped := scopes(masked, keyed)
	// Evaluate heredoc bodies fed to stdin-reading shells.
	for _, h := range heredocs {
		if heredocRuns(l, masked, starts, scoped, h.opener) {
			if op := findRewrite(l, strings.Join(h.body, ""), cwd, root, depth+1, session); op != "" {
				return op
			}
		}
	}
	// Track working directory per subshell scope. cd updates persist only across &&, ;, or newline.
	dirs := map[string]string{"": cwd}
	pendingCd := map[string]string{}
	for _, start := range starts {
		scope := scoped[start]
		key := scopeKey(scope)
		if _, ok := dirs[key]; !ok {
			parent := cwd
			if len(scope) > 0 {
				if dir, ok := dirs[scopeKey(scope[:len(scope)-1])]; ok {
					parent = dir
				}
			}
			dirs[key] = parent
		}
		if pending, ok := pendingCd[key]; ok {
			delete(pendingCd, key)
			switch operatorBefore(masked, start) {
			case "&&", ";", "\n":
				dirs[key] = pending
			}
		}
		env, executable, args, ok := commandParts(wordsAt(l, masked, start))
		if !ok {
			continue
		}
		dir := dirs[key]
		if target := cdTarget(executable, args, dir); target != "" {
			pendingCd[key] = target
			continue
		}
		if inspect := inspectorOf(repoProgram(executable)); inspect != nil {
			if op := inspect(l, executable, args, dir, env, root, depth, session); op != "" {
				return op
			}
		}
	}
	return ""
}

// SelfRepo blocks Windows commands that would rewrite icebath's live source checkout.
func SelfRepo(cfg *config.Config, host *terminal.Terminal, session, command, cwd string) string {
	if runtime.GOOS != "windows" || command == "" {
		return ""
	}
	root := sourceRoot()
	if root == "" {
		return ""
	}
	root = repoResolve(root, string(filepath.Separator))
	if cwd == "" {
		cwd = string(filepath.Separator)
	}
	env := sync.OnceValue(func() map[string]string { return host.SessionEnv(cfg, session) })
	op := findRewrite(shell.Lexer{}, command, repoResolve(cwd, string(filepath.Separator)), root, 0, env)
	if op == "" {
		return ""
	}
	return rewriteRefusal(op, root, filepath.Join(cfg.ProfileDir(cfg.Profile()), "scratch"))
}

// rewriteRefusal formats the block message recommending a separate worktree or shared clone on disk.
func rewriteRefusal(op, root, scratch string) string {
	return fmt.Sprintf("Blocked: `%s` would rewrite icebath's live source checkout (%s) and can mix module versions in this running process. "+
		"Use a separate worktree or a shared clone on real disk, such as `git clone --shared %s %s/<task>`. Avoid /tmp for clones that install "+
		"node or python deps: /tmp is usually RAM-backed tmpfs and a few dependency installs can fill it and ENOSPC other work. Delete the clone when "+
		"the branch is pushed. To change this checkout, stop icebath, run the command externally, then restart icebath.", op, root, root, scratch)
}
