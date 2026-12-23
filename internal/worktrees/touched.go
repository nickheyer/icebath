package worktrees

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TouchedKey is the session config key recording checkouts used by a delegation tree.
const TouchedKey = "_worktrees"

// MaxTouched caps the number of recorded checkouts per session.
const MaxTouched = 200

// Maximum character length preserved for a subagent goal summary.
const goalChars = 160

// Touched records a checkout path worked in by a session or subagent lane.
type Touched struct {
	Path     string `json:"path"`
	Subagent string `json:"subagent_id,omitempty"`
	Goal     string `json:"goal,omitempty"`
}

// Checkout returns the git checkout root containing path (following symlinks), or empty if outside a repository.
func Checkout(path string) string {
	if path == "" {
		return ""
	}
	current := fsx.Written(native(path))
	if !fsx.IsDir(current) {
		current = filepath.Dir(current)
	}
	for {
		if fsx.Exists(filepath.Join(current, ".git")) {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

// gitDirOf returns the .git directory for root, resolving linked worktree gitdir pointers.
func gitDirOf(root string) (string, bool) {
	marker := filepath.Join(root, ".git")
	if !fsx.IsFile(marker) {
		return marker, true
	}
	data, err := os.ReadFile(marker)
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	// git reads a gitfile as "gitdir: " and a path, with only the line ending trimmed, so a path ending in any other space keeps it.
	pointer, ok := strings.CutPrefix(strings.TrimRight(strings.TrimPrefix(string(data), bom), "\r\n"), "gitdir: ")
	if !ok || pointer == "" {
		return "", false
	}
	dir := native(pointer)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	return fsx.Resolved(dir), true
}

// The whitespace git trims from a ref file, its isspace: ASCII space, tab, line feed and carriage return.
const gitSpace = " \t\n\r"

// Head returns the checked-out branch name for root, or empty if detached or unreadable.
func Head(root string) string {
	dir, ok := gitDirOf(root)
	if !ok {
		return ""
	}
	head := filepath.Join(dir, "HEAD")
	if target, err := os.Readlink(head); err == nil {
		return branchOf(filepath.ToSlash(target))
	}
	data, err := os.ReadFile(head)
	if err != nil || !utf8.Valid(data) {
		return ""
	}
	// git trims only ASCII whitespace from HEAD, at its end and after "ref:", so a branch name ending in a Unicode space keeps it.
	ref, ok := strings.CutPrefix(strings.TrimRight(strings.TrimPrefix(string(data), bom), gitSpace), "ref:")
	if !ok {
		return ""
	}
	ref = strings.TrimLeft(ref, gitSpace)
	// Reftable repositories write refs/heads/.invalid in HEAD so git resolves the branch via symbolic-ref, which prints it whole.
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok && !git.BranchName(branch) {
		ref = ""
		if result, err := run(context.Background(), root, nil, 10*time.Second, "symbolic-ref", "-q", "HEAD"); err == nil && result.Code == 0 {
			ref = strings.TrimRight(result.Stdout, "\r\n")
		}
	}
	return branchOf(ref)
}

// branchOf extracts a valid branch name from a refs/heads/ ref.
func branchOf(ref string) string {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || !git.BranchName(branch) || !utf8.ValidString(branch) {
		return ""
	}
	return branch
}

// Main returns the main repository checkout containing root, or root if unreadable.
func Main(root string) string {
	dir, ok := gitDirOf(root)
	if !ok {
		return root
	}
	data, err := os.ReadFile(filepath.Join(dir, "commondir"))
	if err != nil || !utf8.Valid(data) {
		return root
	}
	// git trims only line endings from commondir, matching how it parses a gitfile.
	common := native(strings.TrimRight(strings.TrimPrefix(string(data), bom), "\r\n"))
	if common == "" {
		return root
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	common = fsx.Resolved(common)
	if fsx.Fold(filepath.Base(common)) != ".git" {
		return root
	}
	return filepath.Dir(common)
}

var (
	// Git flags before the subcommand that consume the next word as a value
	gitValued = []string{"-c", "--git-dir", "--work-tree", "--namespace", "--config-env", "--super-prefix", "--attr-source"}
	// Git flags before the subcommand that terminate repository execution
	gitEnds = []string{"--exec-path", "--html-path", "--man-path", "--info-path", "--list-cmds"}
)

// GitDirs returns existing directories passed via git -C flags in command, resolving relative paths and any carried
// shell variables, aliases, or functions from earlier commands in the session. It scans through wrappers, shell -c
// strings, and stdin scripts within the approvals scan budget.
func GitDirs(command string, bases []string, carried *shell.Carried) []string {
	hasCarried := carried != nil && (len(carried.Variables) > 0 || len(carried.Aliases) > 0 || len(carried.Functions) > 0 || carried.Statements != "")
	if !hasCarried && !strings.Contains(strings.ToLower(command), "git") {
		return nil
	}
	roots := make([]string, 0, len(bases))
	for _, base := range bases {
		if base != "" {
			roots = append(roots, native(base))
		}
	}
	var dirs []string
	l := shell.NewIn(command, carried)
	_ = l.Run(func() { gitDirs(l, command, roots, 0, hasCarried, map[string]bool{}, &dirs) })
	return dirs
}

// Maximum nesting of command strings GitDirs reads into.
const maxGitNesting = 8

// gitDirs appends git -C directories found in command and any nested commands it invokes.
func gitDirs(l shell.Lexer, command string, roots []string, depth int, allowIndirect bool, seen map[string]bool, dirs *[]string) {
	if depth > maxGitNesting || seen[command] {
		return
	}
	if !allowIndirect && !strings.Contains(strings.ToLower(command), "git") {
		return
	}
	seen[command] = true
	var nested []string
	for ws := range l.CommandWords(command) {
		words, ok := l.SpanWords(command, ws)
		if !ok {
			continue
		}
		args := shell.Values(words)
		if len(args) == 0 {
			continue
		}
		name := program(l.Deobfuscate(ws.Word))
		if _, isShell := shell.ShellName(name); isShell {
			// Scan command strings passed to shell flags and scripts piped on stdin.
			for _, call := range l.Calls(name, args[1:]) {
				switch {
				case call.Has:
					nested = append(nested, call.Code)
				case call.ReadsStdin(args[1:]):
					if in := l.Input(command, ws.Command); in.Known {
						nested = append(nested, in.Text)
					}
				}
			}
			continue
		}
		if _, wrapper := shell.WrapperName(name); wrapper {
			for _, wrapped := range l.WrappedText(command, ws.Start) {
				if wrapped.Run.Shell {
					nested = append(nested, wrapped.Text)
				}
			}
			// Scan commands a program executes from its stdin (such as sed e or vim Ex mode).
			for _, run := range l.Runs(name, args[1:]) {
				if !run.Executes() {
					continue
				}
				if in := l.Input(command, ws.Command); in.Known {
					commands, _ := run.Typed(in.Text)
					nested = append(nested, commands...)
				}
			}
		}
		if name == "git" {
			*dirs = append(*dirs, gitOperands(args[1:], roots)...)
		}
	}
	nested = append(nested, l.Resolved(command)...)
	for _, text := range nested {
		gitDirs(l, text, roots, depth+1, false, seen, dirs)
	}
}

// gitOperands resolves each -C before git's subcommand relative to the previous -C directory, stopping at an invalid one.
func gitOperands(args, roots []string) []string {
	var dirs []string
	at, lost := "", false
	for i := 0; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		switch option := args[i]; {
		case slices.Contains(gitEnds, option):
			return dirs
		case option == "-C" && i+1 < len(args):
			i++
			if args[i] == "" {
				continue
			}
			if dir := operandDir(args[i], at, lost, roots); dir != "" {
				dirs, at = append(dirs, dir), dir
			} else {
				at, lost = "", true
			}
		case slices.Contains(gitValued, option):
			i++
		}
	}
	return dirs
}

// program extracts the normalized executable name from a command word.
func program(word string) string {
	word = strings.TrimLeft(word, "`")
	seps := "/"
	if runtime.GOOS == "windows" {
		seps = `/\`
		word = strings.TrimSuffix(strings.ToLower(word), ".exe")
	}
	return word[strings.LastIndexAny(word, seps)+1:]
}

// operandDir resolves a git -C operand relative to the prior -C directory or candidate base directories.
func operandDir(operand, at string, lost bool, bases []string) string {
	path := native(fsx.ExpandHome(operand))
	if filepath.IsAbs(path) {
		if path = filepath.Clean(path); fsx.IsDir(path) {
			return path
		}
		return ""
	}
	switch {
	case at != "":
		bases = []string{at}
	case lost:
		return ""
	}
	for _, base := range bases {
		if candidate := filepath.Join(base, path); fsx.IsDir(candidate) {
			return candidate
		}
	}
	return ""
}

// Matches Git Bash drive paths on Windows (/c/x, /mnt/c/x, /cygdrive/c/x).
var bashDrive = lazyRegexp(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])(/.*)?$`)

// native converts Git Bash drive paths to native Windows paths.
func native(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	m := bashDrive().FindStringSubmatch(path)
	if m == nil {
		return path
	}
	return strings.ToUpper(m[1]) + `:\` + strings.TrimLeft(strings.ReplaceAll(m[2], "/", `\`), `\`)
}

// Sentinel error returned when a Touched update is a no-op.
var errUnchanged = errors.New("Checkout record unchanged.")

// Note records touched checkouts for a session or subagent lane at the tip of root's compression chain.
func (w *Worktrees) Note(ctx context.Context, store sessions.Store, root string, lane Touched, dirs []string) {
	if store == nil || root == "" {
		return
	}
	rows := touchedRows(lane, dirs)
	if len(rows) == 0 {
		return
	}
	_, err := store.UpdateAtTip(ctx, root, TouchedKey, func(current json.RawMessage) (any, error) {
		merged, changed := mergeTouched(storedTouched(current), rows)
		if !changed {
			return nil, errUnchanged
		}
		return merged, nil
	})
	if err != nil && !errors.Is(err, errUnchanged) {
		log.Debug().Err(err).Str("session", root).Msg("Failed to record touched checkouts")
	}
}

// touchedRows deduplicates and normalizes checkout records for dirs in order of last use.
func touchedRows(lane Touched, dirs []string) []Touched {
	if lane.Subagent == "" {
		lane.Goal = ""
	}
	lane.Goal = strs.Head(strings.Join(strings.Fields(lane.Goal), " "), goalChars)
	seen := map[string]bool{}
	var rows []Touched
	for i := len(dirs) - 1; i >= 0; i-- {
		top := Checkout(dirs[i])
		if top == "" || seen[fsx.Fold(top)] {
			continue
		}
		seen[fsx.Fold(top)] = true
		row := lane
		row.Path = top
		rows = append(rows, row)
	}
	slices.Reverse(rows)
	return rows
}

// sameTouched reports whether two Touched entries refer to the same lane and checkout path.
func sameTouched(a, b Touched) bool {
	return a.Subagent == b.Subagent && fsx.Fold(a.Path) == fsx.Fold(b.Path)
}

// mergeTouched merges new rows into entries idempotently, keeping subagent lanes ordered by most recent checkout.
func mergeTouched(entries, rows []Touched) ([]Touched, bool) {
	merged := slices.Clone(entries)
	changed := false
	for _, row := range rows {
		index := slices.IndexFunc(merged, func(known Touched) bool { return sameTouched(known, row) })
		if index < 0 {
			if len(merged) < MaxTouched {
				merged, changed = append(merged, row), true
			}
			continue
		}
		if row.Subagent == "" {
			continue
		}
		last := len(merged) - 1
		for last >= 0 && merged[last].Subagent != row.Subagent {
			last--
		}
		if index != last {
			moved := merged[index]
			merged, changed = append(slices.Delete(merged, index, index+1), moved), true
		}
	}
	return merged, changed
}

// storedTouched parses valid Touched entries from raw JSON.
func storedTouched(raw json.RawMessage) []Touched {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var rows []Touched
	for _, item := range items {
		var fields map[string]any
		if json.Unmarshal(item, &fields) != nil {
			continue
		}
		path, _ := fields["path"].(string)
		if path == "" {
			continue
		}
		subagent, _ := fields["subagent_id"].(string)
		goal, _ := fields["goal"].(string)
		rows = append(rows, Touched{Path: path, Subagent: subagent, Goal: goal})
	}
	return rows
}

// TouchedBy returns existing checkouts recorded at the tip of session's compression chain.
func (w *Worktrees) TouchedBy(ctx context.Context, store sessions.Store, session string) ([]Touched, error) {
	if store == nil || session == "" {
		return nil, nil
	}
	tip, err := store.Tip(ctx, session)
	if err != nil {
		return nil, err
	}
	raw, err := store.ConfigValue(ctx, cmp.Or(tip, session), TouchedKey)
	if err != nil {
		return nil, err
	}
	var live []Touched
	for _, row := range storedTouched(raw) {
		if fsx.IsDir(row.Path) {
			live = append(live, row)
		}
	}
	return live, nil
}
