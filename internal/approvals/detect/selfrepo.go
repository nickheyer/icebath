package detect

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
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

func repoResolve(p, base string, box *terminal.Exposure) string {
	if box == nil {
		joined := fsx.ExpandHome(p)
		if !filepath.IsAbs(joined) {
			joined = filepath.Join(base, joined)
		}
		return fsx.Resolved(joined)
	}
	p = filepath.ToSlash(p)
	if p == "" {
		return ""
	}
	switch {
	case p == "~":
		if box.Home == "" {
			return ""
		}
		p = box.Home
	case strings.HasPrefix(p, "~/"):
		if box.Home == "" {
			return ""
		}
		p = path.Join(box.Home, p[2:])
	case !strings.HasPrefix(p, "/"):
		base = filepath.ToSlash(base)
		if !strings.HasPrefix(base, "/") {
			return ""
		}
		p = strings.TrimRight(base, "/") + "/" + p
	}
	return box.Resolved(p)
}

// repoWithin reports whether path p (a host path when box is nil, or a resolved sandbox path otherwise) lies inside host root.
func repoWithin(p, root string, box *terminal.Exposure) bool {
	if p == "" {
		return false
	}
	if box == nil {
		return fsx.Within(p, root)
	}
	host := box.Host(p)
	return host != "" && fsx.Within(fsx.Resolved(host), root)
}

// repoSame reports whether path p refers to the same directory as host root.
func repoSame(p, root string, box *terminal.Exposure) bool {
	if p == "" {
		return false
	}
	if box == nil {
		return samePath(p, root)
	}
	host := box.Host(p)
	return host != "" && samePath(fsx.Resolved(host), root)
}

// repoIsDir reports whether resolved path p is a directory. Inside a sandbox, mounted directories and synthetic mount parents are
// verified via box.Lstat, while unmounted sandbox directories return true only when allowPrivate is set.
func repoIsDir(p string, box *terminal.Exposure, allowPrivate bool) bool {
	if p == "" {
		return false
	}
	if box == nil {
		return fsx.IsDir(p)
	}
	if info, err := box.Lstat(p); err == nil {
		return info.IsDir()
	}
	return allowPrivate && box.Host(p) == ""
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

// wordsAt reads up to 64 deobfuscated words from the simple command at start, stopping at newlines or comments and skipping
// redirections and their targets so bash -c 2>/dev/null 'x' parses as bash -c 'x'.
func wordsAt(l shell.Lexer, command string, start int) []string {
	found, _ := l.Words(command, start)
	var words []string
	for _, w := range shell.Arguments(found) {
		if len(words) == 64 {
			break
		}
		words = append(words, l.Deobfuscate(w.Raw))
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
		if optionTakesNext(words[i], withArg) {
			i += 2
		} else {
			i++
		}
	}
	return i
}

// optionTakesNext reports whether option word consumes the next word as its value: a long option in withArg without '=', or a short
// flag cluster ending with its first option in withArg (sudo -Eu root takes root, while sudo -uroot does not).
func optionTakesNext(word string, withArg map[string]bool) bool {
	if strings.HasPrefix(word, "--") {
		return !strings.Contains(word, "=") && withArg[word]
	}
	for k := 1; k < len(word); k++ {
		if withArg["-"+word[k:k+1]] {
			return k == len(word)-1
		}
	}
	return false
}

// commandParts separates leading env assignments and unwraps wrapper commands through the wrapper table across all option interpretations
// (command -v runs nothing). Each returned slice holds a command word and its arguments, with shell strings normalized as sh -c STRING and
// env assignments merged into the leading assignments.
func commandParts(words []string) (map[string]string, [][]string) {
	env := map[string]string{}
	assign := func(word string) {
		name, value, _ := strings.Cut(word, "=")
		env[name] = value
	}
	i := 0
	for i < len(words) && shell.Assigns(words[i]) {
		assign(words[i])
		i++
	}
	var out [][]string
	pending, seen := []int{i}, map[int]bool{}
	for len(pending) > 0 && len(seen) <= maxRepoDepth*maxRepoDepth {
		k := pending[0]
		pending = pending[1:]
		if k >= len(words) || seen[k] {
			continue
		}
		seen[k] = true
		if _, wrapper := shell.WrapperName(words[k]); !wrapper {
			out = append(out, words[k:])
			continue
		}
		// A program that does its own work, such as git, is a command to inspect itself, beside the commands its options run.
		if shell.Ordinary(words[k]) {
			out = append(out, words[k:])
		}
		args := words[k+1:]
		for _, run := range shell.Runs(words[k], args) {
			switch {
			case run.Remote:
			case run.Shell:
				out = append(out, []string{"sh", "-c", run.Code})
			case run.At >= run.End:
				// A run without words only says what the program does with its standard input.
			case run.Fill != "" || run.End != len(args):
				out = append(out, run.Argv(args))
			default:
				for _, word := range args[:run.At] {
					if shell.Assignment(word) {
						assign(word)
					}
				}
				pending = append(pending, k+1+run.At)
			}
		}
	}
	return env, out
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

// cdTarget returns the resolved target directory for a cd or pushd command if it exists. When running inside a sandbox, cd to an
// unmounted sandbox path is tracked only when cwd is outside root so a failed cd from inside root cannot mask a rewrite in cwd.
func cdTarget(executable string, args []string, cwd, cdpath, root string, box *terminal.Exposure) string {
	if name := repoProgram(executable); name != "cd" && name != "pushd" {
		return ""
	}
	i := skipOptions(args, 0, noOptions)
	if i >= len(args) || args[i] == "-" {
		return ""
	}
	dir := args[i]
	// A relative folder not written from . or .. is looked up in each CDPATH folder first, an empty entry standing for the current one.
	isAbs := filepath.IsAbs(dir) || box != nil && strings.HasPrefix(filepath.ToSlash(dir), "/")
	if cdpath != "" && !isAbs && !strings.HasPrefix(dir, "~") && dir != "." && dir != ".." &&
		!strings.HasPrefix(dir, "./") && !strings.HasPrefix(dir, "../") && !strings.HasPrefix(dir, `.\`) && !strings.HasPrefix(dir, `..\`) {
		for _, base := range cdpathFolders(cdpath, box) {
			resolvedBase := cwd
			if base != "" {
				resolvedBase = repoResolve(base, cwd, box)
			}
			if target := repoResolve(dir, resolvedBase, box); repoIsDir(target, box, false) {
				return target
			}
		}
	}
	target := repoResolve(dir, cwd, box)
	allowPrivate := box != nil && !repoWithin(cwd, root, box)
	if repoIsDir(target, box, allowPrivate) {
		return target
	}
	return ""
}

// cdpathFolders splits a CDPATH value at colons, converting Windows MSYS paths to host form when running locally.
func cdpathFolders(cdpath string, box *terminal.Exposure) []string {
	folders := strings.Split(cdpath, ":")
	if box != nil {
		return folders
	}
	for i, folder := range folders {
		folders[i] = hostForm(folder)
	}
	return folders
}

// hostForm converts a shell-variable path to host format (for example turning MSYS /c/src into C:\src on Windows), leaving other paths unchanged.
func hostForm(path string) string {
	if runtime.GOOS != "windows" || len(path) < 2 || path[0] != '/' || (path[1]|0x20) < 'a' || (path[1]|0x20) > 'z' ||
		len(path) > 2 && path[2] != '/' {
		return path
	}
	return strings.ToUpper(path[1:2]) + `:\` + filepath.FromSlash(strings.TrimPrefix(path[2:], "/"))
}

// shellScripts returns each inline -c script a shell invocation runs under any option grammar its name may follow.
func shellScripts(executable string, args []string) []string {
	var out []string
	for _, call := range shell.Calls(executable, args) {
		if call.Has && call.Code != "" && !slices.Contains(out, call.Code) {
			out = append(out, call.Code)
		}
	}
	return out
}

// readsStdin reports whether words invoke a shell that, under some option grammar its name may follow, reads its commands from
// standard input: no -c script and no script file operand, or -s.
func readsStdin(words []string) bool {
	_, commands := commandParts(words)
	return slices.ContainsFunc(commands, func(argv []string) bool {
		if !isShell(argv[0]) {
			return false
		}
		args := argv[1:]
		return slices.ContainsFunc(shell.Calls(argv[0], args), func(call shell.Call) bool { return call.ReadsStdin(args) })
	})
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

// gitTargets parses global git options and environment variables for the directory git runs in (-C), explicit work tree
// (--work-tree or GIT_WORK_TREE), explicit repository (--git-dir or GIT_DIR, stripping a trailing .git directory to its checkout),
// subcommand, remaining arguments, and -c alias definitions.
func gitTargets(args []string, dir string, env map[string]string, box *terminal.Exposure) (target, tree, repository, subcommand string,
	rest []string, aliases map[string]string) {
	target, workTree, gitDir := dir, "", ""
	aliases = map[string]string{}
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
			target = repoResolve(value, target, box)
		case strings.HasPrefix(option, "--work-tree") && has:
			workTree = value
		case option == "--git-dir" && has:
			gitDir = value
		case option == "-c" && has:
			if key, alias, ok := strings.Cut(value, "="); ok && strings.HasPrefix(pythonLowerName(key), "alias.") {
				aliases[pythonLowerName(key[6:])] = alias
			}
		}
		if value, ok := strings.CutPrefix(arg, "--git-dir="); ok {
			gitDir = value
		}
	}
	envForm := func(v string) string {
		if box != nil {
			return v
		}
		return hostForm(v)
	}
	if explicit := cmp.Or(workTree, envForm(env["GIT_WORK_TREE"])); explicit != "" {
		tree = repoResolve(explicit, target, box)
	}
	if named := cmp.Or(gitDir, envForm(env["GIT_DIR"])); named != "" {
		repository = repoResolve(named, target, box)
		if box != nil {
			if path.Base(repository) == ".git" {
				repository = path.Dir(repository)
			}
		} else if filepath.Base(repository) == ".git" {
			repository = filepath.Dir(repository)
		}
	}
	if i < len(args) {
		return target, tree, repository, pythonLowerName(args[i]), args[i+1:], aliases
	}
	return target, tree, repository, "", nil, aliases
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
func gitWorktree(args []string, cwd, root string, box *terminal.Exposure) string {
	at := skipOptions(args, 0, noOptions)
	action := ""
	if at < len(args) {
		action = pythonLowerName(args[at])
	}
	target := skipOptions(args, at+1, noOptions)
	if worktreeTargets[action] && target < len(args) && repoSame(repoResolve(args[target], cwd, box), root, box) {
		return "git worktree " + action
	}
	return ""
}

// gitAlias resolves a configured git alias in target using the session environment overlaid with command env vars.
func gitAlias(executable, target, alias string, env map[string]string, session func() map[string]string) string {
	if target == "" {
		return ""
	}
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
	session func() map[string]string, box *terminal.Exposure) string {
	// The command's environment is the session's with the line's own assignments over it.
	variables := map[string]string{}
	maps.Copy(variables, session())
	maps.Copy(variables, env)
	start, tree, repository, subcommand, rest, aliases := gitTargets(args, dir, variables, box)
	target := cmp.Or(tree, start)
	switch {
	case subcommand == "":
		return ""
	// worktree takes its target path as an operand, regardless of current directory.
	case subcommand == "worktree":
		return gitWorktree(rest, target, root, box)
	case !repoWithin(target, root, box) && !repoWithin(repository, root, box):
		return ""
	case rewritesTree(subcommand, rest):
		return "git " + subcommand
	case gitBuiltins[subcommand] || depth >= maxRepoDepth:
		return ""
	}
	alias, ok := aliases[subcommand]
	if !ok {
		hostTarget := target
		if box != nil {
			hostTarget = cmp.Or(box.Host(target), box.Host(repository))
		}
		alias = gitAlias(executable, hostTarget, subcommand, env, session)
	}
	if alias == "" {
		return ""
	}
	if script, shellAlias := strings.CutPrefix(alias, "!"); shellAlias {
		return findRewrite(l, script, target, root, depth+1, session, box)
	}
	words, err := shell.SplitPunct(alias, "", false)
	if err != nil {
		return ""
	}
	return inspectGit(l, executable, append(words, rest...), target, map[string]string{}, root, depth+1, session, box)
}

func inspectGitHub(_ shell.Lexer, executable string, args []string, dir string, _ map[string]string, root string, _ int,
	_ func() map[string]string, box *terminal.Exposure) string {
	if !repoWithin(dir, root, box) {
		return ""
	}
	if i := skipOptions(args, 0, strs.Set("-R", "--repo", "--hostname")); i+1 < len(args) && args[i] == "pr" && args[i+1] == "checkout" {
		return repoProgram(executable) + " pr checkout"
	}
	return ""
}

func inspectShell(l shell.Lexer, executable string, args []string, dir string, _ map[string]string, root string, depth int,
	session func() map[string]string, box *terminal.Exposure) string {
	for _, script := range shellScripts(executable, args) {
		if op := findRewrite(l, script, dir, root, depth+1, session, box); op != "" {
			return op
		}
	}
	return ""
}

// inspector inspects a single command invocation and returns the rewriting operation name, or empty if safe.
type inspector func(l shell.Lexer, executable string, args []string, dir string, env map[string]string, root string, depth int,
	session func() map[string]string, box *terminal.Exposure) string

func inspectorOf(name string) inspector {
	switch {
	case name == "git":
		return inspectGit
	case name == "gh" || name == "hub":
		return inspectGitHub
	case isShell(name):
		return inspectShell
	}
	return nil
}

// findRewrite returns the first operation in command that rewrites host checkout root, or empty if none does. When box is non-nil,
// cwd and command paths are resolved in sandbox space and mapped through box before comparing against root.
func findRewrite(l shell.Lexer, command, cwd, root string, depth int, session func() map[string]string, box *terminal.Exposure) string {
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
			if op := findRewrite(l, strings.Join(h.body, ""), cwd, root, depth+1, session, box); op != "" {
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
		env, commands := commandParts(wordsAt(l, masked, start))
		if len(commands) == 0 {
			continue
		}
		dir := dirs[key]
		cdpath, set := env["CDPATH"]
		if !set {
			cdpath = session()["CDPATH"]
		}
		if target := cdTarget(commands[0][0], commands[0][1:], dir, cdpath, root, box); target != "" {
			pendingCd[key] = target
			continue
		}
		for _, argv := range commands {
			if inspect := inspectorOf(repoProgram(argv[0])); inspect != nil {
				if op := inspect(l, argv[0], argv[1:], dir, env, root, depth, session, box); op != "" {
					return op
				}
			}
		}
	}
	// Every other program the shared reader finds the command runs (stdin programs, inline interpreter code, PowerShell code, cmd /c,
	// and variable-expanded copies) is inspected the same way. Carried state commands run once at the top level.
	carried := l.Carried()
	if depth > 0 {
		carried = carried.Nested()
	}
	payloads, _, _ := readPayloads(command, carried)
	for _, payload := range payloads {
		if op := findRewrite(l, payload, cwd, root, depth+1, session, box); op != "" {
			return op
		}
	}
	return ""
}

// SelfRepo blocks Windows commands that would rewrite icebath's live source checkout. carried supplies prior session shell state (nil
// when starting fresh), overlaying its variables (GIT_DIR, GIT_WORK_TREE, CDPATH, etc.) on the session environment and inspecting its
// functions, aliases, and statements alongside the command.
func SelfRepo(cfg *config.Config, host *terminal.Terminal, session, command, cwd string, carried *shell.Carried) string {
	return SelfRepoIn(cfg, host, nil, session, command, cwd, carried)
}

// SelfRepoIn is SelfRepo for a command running inside sandbox box (nil when running directly on the host). In a sandbox, cwd and
// command paths are resolved in sandbox space and mapped to host paths through box before comparing against the live checkout.
func SelfRepoIn(cfg *config.Config, host *terminal.Terminal, box *terminal.Exposure, session, command, cwd string,
	carried *shell.Carried) string {
	if runtime.GOOS != "windows" || command == "" || box != nil && len(box.Mounts) == 0 {
		return ""
	}
	root := sourceRoot()
	if root == "" {
		return ""
	}
	root = repoResolve(root, string(filepath.Separator), nil)
	startCwd := ""
	if box == nil {
		if cwd == "" {
			cwd = string(filepath.Separator)
		}
		startCwd = repoResolve(cwd, string(filepath.Separator), nil)
	} else {
		startCwd = repoResolve(cwd, "", box)
	}
	env := sync.OnceValue(func() map[string]string {
		if box != nil {
			return carriedEnv(nil, carried)
		}
		return carriedEnv(host.SessionEnv(cfg, session), carried)
	})
	op := findRewrite(shell.Lexer{}.In(carried), command, startCwd, root, 0, env, box)
	if op == "" {
		return ""
	}
	return rewriteRefusal(op, root, filepath.Join(cfg.ProfileDir(cfg.Profile()), "scratch"))
}

// carriedEnv builds the initial command environment by overlaying carried state variable assignments on top of base.
func carriedEnv(base map[string]string, carried *shell.Carried) map[string]string {
	vars := maps.Clone(base)
	if vars == nil {
		vars = map[string]string{}
	}
	maps.Copy(vars, carried.Exported())
	return vars
}

// rewriteRefusal formats the block message recommending a separate worktree or shared clone on disk.
func rewriteRefusal(op, root, scratch string) string {
	return fmt.Sprintf("Blocked: `%s` would rewrite icebath's live source checkout (%s) and can mix module versions in this running process. "+
		"Use a separate worktree or a shared clone on real disk, such as `git clone --shared %s %s/<task>`. Avoid /tmp for clones that install "+
		"node or python deps: /tmp is usually RAM-backed tmpfs and a few dependency installs can fill it and ENOSPC other work. Delete the clone when "+
		"the branch is pushed. To change this checkout, stop icebath, run the command externally, then restart icebath.", op, root, root, scratch)
}
