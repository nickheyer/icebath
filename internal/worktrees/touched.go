package worktrees

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// TouchedKey is the model settings key of the root session of a delegation tree that records the checkouts its lanes worked in
const TouchedKey = "_worktrees"

// MaxTouched is the most rows one record keeps: a new checkout past it is not recorded
const MaxTouched = 200

// Characters of a subagent's task its rows keep as their goal
const goalChars = 160

// Touched is one checkout a conversation worked in: its top folder, and the subagent lane that worked there with its task, both empty for
// the conversation itself
type Touched struct {
	Path     string `json:"path"`
	Subagent string `json:"subagent_id,omitempty"`
	Goal     string `json:"goal,omitempty"`
}

// Checkout returns the checkout the path belongs to, its links followed: the nearest folder at or above it that holds a .git entry, a
// folder for a main checkout and a file for a linked worktree. Empty outside one. No git runs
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

// Git folder of the checkout: its .git folder, or the folder the gitdir line of a linked worktree's .git file names. False when that file
// is no such pointer
func gitDirOf(root string) (string, bool) {
	marker := filepath.Join(root, ".git")
	if !fsx.IsFile(marker) {
		return marker, true
	}
	data, err := os.ReadFile(marker)
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	pointer, ok := strings.CutPrefix(strings.TrimSpace(strings.TrimPrefix(string(data), bom)), "gitdir:")
	if !ok {
		return "", false
	}
	dir := native(strings.TrimSpace(pointer))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	return fsx.Resolved(dir), true
}

// Head returns the branch the checkout has checked out, read from the HEAD of its git folder. Empty when it is detached or can't be read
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
	ref, ok := strings.CutPrefix(strings.TrimSpace(strings.TrimPrefix(string(data), bom)), "ref:")
	if !ok {
		return ""
	}
	ref = strings.TrimSpace(ref)
	// A repository that keeps its refs in a reftable names refs/heads/.invalid in its HEAD file, so git reads the branch from the table
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok && !git.BranchName(branch) {
		ref, _, _ = output(context.Background(), root, 10*time.Second, "symbolic-ref", "-q", "HEAD")
	}
	return branchOf(ref)
}

// Branch a full ref names, empty for a ref outside refs/heads and for a name git takes for no branch
func branchOf(ref string) string {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || !git.BranchName(branch) || !utf8.ValidString(branch) {
		return ""
	}
	return branch
}

// Main returns the main checkout of the repository the checkout belongs to: the folder above the git folder its commondir names. The
// checkout itself for a main checkout and whenever its git folder can't be read. Every worktree of a repository shares its remotes
func Main(root string) string {
	dir, ok := gitDirOf(root)
	if !ok {
		return root
	}
	data, err := os.ReadFile(filepath.Join(dir, "commondir"))
	if err != nil || !utf8.Valid(data) {
		return root
	}
	common := native(strings.TrimSpace(strings.TrimPrefix(string(data), bom)))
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

// Characters a shell reads as operators, each run of them a word of its own
const shellPunct = "();<>|&"

var (
	// Options of git before its subcommand whose value is the next word
	gitValued = strs.Set("-c", "--git-dir", "--work-tree", "--namespace", "--config-env", "--super-prefix", "--attr-source")
	// Options of git before its subcommand after which git prints what was asked or refuses, and works in no folder
	gitEnds = strs.Set("--exec-path", "--html-path", "--man-path", "--info-path", "--list-cmds")
)

// GitDirs returns the folders the git -C options of the command name, in the order they come, each an existing folder. A relative one is
// read against the folder an earlier -C of the same git left it in, otherwise against the first of the bases it is a folder under, such as
// where the command ended and where it started. The scripts a POSIX shell runs with -c are read too. None when the quoting doesn't close
func GitDirs(command string, bases []string) []string {
	if !strings.Contains(strings.ToLower(command), "git") {
		return nil
	}
	words, err := shell.SplitPunct(command, shellPunct, true)
	if err != nil {
		return nil
	}
	roots := make([]string, 0, len(bases))
	for _, base := range bases {
		if base != "" {
			roots = append(roots, native(base))
		}
	}
	var dirs []string
	for i := 0; i < len(words); i++ {
		name := program(words[i])
		if shell.Shells[name] {
			if script, ok := shellScript(words[i+1:]); ok {
				dirs = append(dirs, GitDirs(script, roots)...)
			}
			continue
		}
		if name != "git" {
			continue
		}
		// Each -C of one git starts from where the one before it left git, and git stops at one it can't enter
		at, lost := "", false
	options:
		for i+1 < len(words) && strings.HasPrefix(words[i+1], "-") {
			i++
			switch option := words[i]; {
			case gitEnds[option]:
				break options
			case option == "-C" && i+1 < len(words):
				i++
				if words[i] == "" {
					continue
				}
				if dir := operandDir(words[i], at, lost, roots); dir != "" {
					dirs, at = append(dirs, dir), dir
				} else {
					at, lost = "", true
				}
			case gitValued[option]:
				i++
			}
		}
	}
	return dirs
}

// Name of the program a word runs: what follows its last slash, a leading backtick dropped, on Windows in lower case without .exe
func program(word string) string {
	word = strings.TrimLeft(word, "`")
	seps := "/"
	if runtime.GOOS == "windows" {
		seps = `/\`
		word = strings.TrimSuffix(strings.ToLower(word), ".exe")
	}
	return word[strings.LastIndexAny(word, seps)+1:]
}

// Script a POSIX shell runs with -c, read from the words after the shell, and whether it runs one
func shellScript(args []string) (string, bool) {
	command := false
	for i := 0; i < len(args); i++ {
		word := args[i]
		switch {
		case word == "--" || word == "-":
			if command && i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		case word == "--rcfile" || word == "--init-file":
			i++
		case strings.HasPrefix(word, "--"):
		case len(word) > 1 && (word[0] == '-' || word[0] == '+'):
			command = command || word[0] == '-' && strings.ContainsRune(word[1:], 'c')
			// -o and -O name a shell option in the next word
			if last := word[len(word)-1]; last == 'o' || last == 'O' {
				i++
			}
		default:
			return word, command
		}
	}
	return "", false
}

// Folder a git -C operand names, empty when it names none: an absolute one as it is, a relative one against the folder the -C before it
// left git in, none after one git could not enter, otherwise against the first of the bases under which it is a folder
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

// A drive path as Git Bash writes it on Windows: /c/x, /mnt/c/x or /cygdrive/c/x
var bashDrive = regexp.MustCompile(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])(/.*)?$`)

// Path in the form of this system: on Windows a drive path Git Bash wrote in its native form, elsewhere as it is
func native(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	m := bashDrive.FindStringSubmatch(path)
	if m == nil {
		return path
	}
	return strings.ToUpper(m[1]) + `:\` + strings.TrimLeft(strings.ReplaceAll(m[2], "/", `\`), `\`)
}

// What the edit of a record gives back when it would not change it, so nothing is written
var errUnchanged = errors.New("The record of checkouts is unchanged.")

// Note records the checkouts of the folders a finished tool call worked in on the record of root, the root session of the delegation tree
// of the lane that made the call, through the store's write at the tip of root's compression chain. A failed write is only logged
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
		log.Debug().Err(err).Str("session", root).Msg("The checkouts a session worked in could not be recorded")
	}
}

// Rows of the lane for the checkouts of the folders, in the order the folders were used, each checkout once at its last use. A lane with
// no subagent is the conversation's own and has no goal, and a goal keeps its first goalChars characters with its spaces collapsed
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

// Whether two rows are of one checkout and one lane, paths compared as this system compares them
func sameTouched(a, b Touched) bool {
	return a.Subagent == b.Subagent && fsx.Fold(a.Path) == fsx.Fold(b.Path)
}

// Record with the rows added, and whether that changed it: a row new to its lane is added while the record holds fewer than MaxTouched,
// and a subagent lane back at a checkout it left moves that row to the end, as a lane's last row is where it works now. The conversation's
// own rows never move. It has no effects, so a write the store retries runs it again safely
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

// Well-formed rows of a stored record: objects with a path, a subagent and a goal that are not text read as none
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

// TouchedBy returns the checkouts the conversation of the session and its subagents worked in, in the order of the record at the tip of
// the session's compression chain. A checkout whose folder is gone is left out, as a removed worktree is finished work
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
