package approvals

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	// git subcommands that read repository data without modifying repository or work-tree files (unless output flags are passed).
	gitReading = strs.Set("status", "log", "show", "diff", "blame", "annotate", "ls-files", "ls-tree", "ls-remote", "rev-parse", "rev-list",
		"describe", "grep", "shortlog", "cat-file", "version", "help", "show-ref", "for-each-ref", "name-rev", "merge-base", "diff-tree",
		"diff-files", "diff-index", "whatchanged", "count-objects", "check-ignore", "check-attr", "var", "archive", "show-branch", "cherry",
		"range-diff", "verify-commit", "verify-tag", "fsck", "branch", "tag", "remote", "config", "reflog", "stash", "worktree", "submodule",
		"notes")
	// git subcommands that modify repository metadata (objects, refs, index, config) without writing work-tree files.
	gitKeepsTree = strs.Set("add", "commit", "push", "fetch", "tag", "branch", "notes", "remote", "gc", "prune", "repack", "update-ref",
		"update-index", "config", "symbolic-ref", "pack-refs", "reflog", "maintenance", "fsck", "commit-tree", "write-tree", "hash-object",
		"mktag", "mktree", "pack-objects", "unpack-objects", "index-pack", "prune-packed", "replace", "rerere", "credential", "commit-graph",
		"multi-pack-index", "send-pack", "bundle", "fast-import", "interpret-trailers", "update-server-info", "request-pull", "send-email")
)

// git checks git commands against locked skills and skills records: explicit output destinations, the active `.git` directory, and
// destructive work-tree operations (`clean`, `rm`, `mv`, `restore`, `checkout` of paths, `reset --hard`, `worktree remove/move`).
func (s *lockScope) git(verb string, args []string, w *where, assignments []string) string {
	if verb != "git" {
		return ""
	}
	env := map[string]string{"GIT_WORK_TREE": s.env["GIT_WORK_TREE"], "GIT_DIR": s.env["GIT_DIR"]}
	for _, word := range assignments {
		if name, value, ok := strings.Cut(word, "="); ok && (name == "GIT_WORK_TREE" || name == "GIT_DIR") {
			env[name] = s.expandVars(value)
		}
	}
	at, tree, dir := w, env["GIT_WORK_TREE"], env["GIT_DIR"]
	rest := args
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		flag, value, eq := strings.Cut(rest[0], "=")
		rest = rest[1:]
		if !eq && shell.GitTakesValue(flag) && len(rest) > 0 {
			value, rest = rest[0], rest[1:]
		}
		switch flag {
		case "-C":
			// Each -C resolves relative to the directory selected by previous -C flags.
			paths, known := s.expand(value, at)
			if !known {
				paths = []string{""}
			}
			at = &where{dirs: paths}
		case "--work-tree":
			tree = value
		case "--git-dir":
			dir = value
		case "-c":
			if key, setting, _ := strings.Cut(value, "="); strings.EqualFold(key, "core.worktree") {
				tree = setting
			}
		}
	}
	if len(rest) == 0 {
		return ""
	}
	sub, subArgs := rest[0], rest[1:]
	short := "o"
	if sub == "config" {
		short = "f"
	}
	written := []string{valueOf(subArgs, short, []string{"output", "file", "output-directory"}, true, "")}
	switch sub {
	case "clone":
		ops := parted(subArgs, "obujc", []string{"origin", "branch", "upload-pack", "reference", "reference-if-able", "separate-git-dir",
			"depth", "template", "config", "jobs", "shallow-since", "shallow-exclude", "filter", "bundle-uri", "server-option"})
		switch {
		case len(ops) > 1:
			written = append(written, ops[1])
		case len(ops) == 1:
			_, name := s.cutPath(strings.TrimSuffix(strings.TrimRight(filepath.ToSlash(ops[0]), "/"), ".git"))
			written = append(written, name)
		}
	case "init":
		written = append(written, here(parted(subArgs, "b", []string{"template", "separate-git-dir", "object-format", "initial-branch",
			"shared"}))...)
	case "worktree":
		if ops := parted(subArgs, "bB", []string{"reason"}); len(ops) > 1 && ops[0] == "add" {
			written = append(written, ops[1])
		}
	case "merge-file":
		if ops := parted(subArgs, "L", nil); len(ops) > 0 && !slices.Contains(subArgs, "-p") && !slices.Contains(subArgs, "--stdout") {
			written = append(written, ops[0])
		}
	case "bundle":
		if ops := parted(subArgs, "", nil); len(ops) > 1 && ops[0] == "create" {
			written = append(written, ops[1])
		}
	}
	for _, word := range written {
		if word == "" || word == "-" {
			continue
		}
		if refusal := s.hit(word, at, insideOnly); refusal != "" {
			return refusal
		}
	}
	if gitReads(sub, subArgs) {
		return ""
	}
	top := "."
	if tree == "" {
		top = s.repository(at)
	}
	if refusal := s.hit(cmp.Or(dir, s.joinClean(top, ".git")), at, insideOnly); refusal != "" {
		return refusal
	}
	return s.gitTree(sub, subArgs, at, cmp.Or(tree, top), tree != "")
}

// gitTree checks work-tree effects for a non-read-only git subcommand:
//   - metadata-only subcommands (gitKeepsTree) are allowed
//   - destructive work-tree subcommands (clean, rm, mv, restore, path checkout, reset --hard, worktree remove/move) refuse any target at,
//     inside, or above a locked skill or skills record
//   - other work-tree subcommands (branch checkout, switch, pull, merge, rebase, stash) are allowed across a project containing locked
//     skills unless an operand directly targets an existing path inside a locked skill or skills record
func (s *lockScope) gitTree(sub string, args []string, at *where, tree string, given bool) string {
	if gitKeepsTree[sub] {
		return ""
	}
	has := func(letter byte, long string, least int) bool {
		return slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, letter, "", long, least) })
	}
	var named, paths []string
	split := slices.Index(args, "--")
	if split >= 0 {
		named, paths = operands(args[:split]), args[split+1:]
	} else {
		named = operands(args)
	}
	whole := at
	if given {
		if tops, known := s.expand(tree, at); known && len(tops) > 0 && !slices.ContainsFunc(at.dirs, func(dir string) bool {
			return dir != "" && slices.ContainsFunc(tops, func(top string) bool { return s.withinPath(dir, top) })
		}) {
			at = &where{dirs: tops}
		}
	}
	existing := func(words []string) []string {
		var out []string
		for _, word := range words {
			found, known := s.expand(word, at)
			if !known || slices.ContainsFunc(found, func(p string) bool { _, err := s.lstat(p); return err == nil }) {
				out = append(out, word)
			}
		}
		return out
	}
	var doomed []string
	switch sub {
	case "clean":
		doomed = here(slices.Concat(named, paths))
	case "rm":
		if !has(0, "cached", 3) {
			doomed = slices.Concat(named, paths)
		}
	case "mv":
		doomed = slices.Concat(named, paths)
	case "restore":
		if has('W', "worktree", 1) || !has('S', "staged", 2) {
			doomed = here(slices.Concat(named, paths))
		}
	case "checkout":
		switch {
		case has('p', "patch", 1) && split < 0 && len(named) == 0:
			doomed = []string{"."}
		case split >= 0:
			doomed = here(paths)
		case len(named) > 1:
			doomed = named[1:]
		default:
			doomed = existing(named)
		}
	case "reset":
		if has(0, "hard", 2) {
			if refusal := s.hit(tree, whole, anyAbove); refusal != "" {
				return refusal
			}
		}
	case "worktree":
		if len(named) > 1 && (named[0] == "remove" || named[0] == "move") {
			doomed = named[1:]
		}
	}
	if refusal := s.firstHit(doomed, at, anyAbove); refusal != "" {
		return refusal
	}
	return s.firstHit(existing(slices.Concat(named, paths)), at, insideOnly)
}

// repository climbs from w's single working directory to locate the nearest ancestor containing `.git`, or returns "." if none is found.
func (s *lockScope) repository(w *where) string {
	if len(w.dirs) != 1 || w.dirs[0] == "" {
		return "."
	}
	for at := s.physical(w.dirs[0]); ; at = s.dirPath(at) {
		if _, err := s.lstat(s.joinClean(at, ".git")); err == nil {
			return at
		}
		if s.dirPath(at) == at {
			return "."
		}
	}
}

// gitReads reports whether git subcommand sub with args only reads repository state without writing files.
func gitReads(sub string, args []string) bool {
	has := func(names ...string) bool {
		return slices.ContainsFunc(args, func(arg string) bool {
			name, _, _ := strings.Cut(arg, "=")
			return slices.Contains(names, name)
		})
	}
	first := ""
	if ops := parted(args, "", nil); len(ops) > 0 {
		first = ops[0]
	}
	switch sub {
	case "diff", "log", "show", "archive":
		return !has("--output", "-o")
	case "branch":
		return !has("-d", "-D", "-m", "-M", "-c", "-C", "--delete", "--move", "--copy", "-u", "--set-upstream-to", "--unset-upstream",
			"--edit-description", "-f", "--force") && (first == "" || has("-l", "--list", "-a", "--all", "-r", "--remotes", "--contains",
			"--merged", "--no-merged", "--points-at"))
	case "tag":
		return first == "" || has("-l", "--list", "-v", "--verify", "--contains", "--merged", "--no-merged", "--points-at")
	case "remote":
		return first == "" || first == "show" || first == "get-url"
	case "config":
		return !has("--file", "-f") && (has("--get", "--get-all", "--get-regexp", "--get-urlmatch", "--list",
			"-l") || first == "get" || first == "list")
	case "reflog":
		return first == "" || first == "show"
	case "fsck":
		return !has("--lost-found")
	case "stash":
		return first == "list" || first == "show"
	case "worktree":
		return first == "list"
	case "submodule":
		return first == "status" || first == "summary"
	case "notes":
		return first == "" || first == "list" || first == "show"
	}
	return gitReading[sub]
}
