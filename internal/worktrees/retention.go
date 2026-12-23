package worktrees

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Directories skipped when scanning for nested repositories.
var opaque = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"node_modules": true, ".venv": true, "venv": true, "__pycache__": true, ".pytest_cache": true, ".mypy_cache": true,
		".ruff_cache": true, ".tox": true, ".next": true, ".turbo": true, ".cache": true, ".gradle": true,
	}
})

// Worktree-local ref namespaces checked for unmerged commits.
var ownRefs = []string{"refs/worktree/", "refs/bisect/", "refs/rewritten/"}

// Maximum directory entries walked before assuming an ignored subtree may contain a repository.
const scanEntries = 200_000

// Removal blocker action codes.
const (
	KeepUnarchivable   = "keep-unarchivable"
	KeepWorktreeRefs   = "keep-worktree-refs"
	KeepLargeUntracked = "keep-large-untracked"
	KeepSubmoduleWork  = "keep-submodule-work"
)

// RemovalBlock explains why removing a worktree would lose data.
type RemovalBlock struct {
	Action string
	Reason string
}

// checkEnv returns a lockless, hardened git environment for read-only checks.
func checkEnv(ctx context.Context, tree string) (map[string]string, error) {
	env, err := archiveEnv(ctx, tree, "")
	if err != nil {
		return nil, err
	}
	return lockless(env), nil
}

func checkGit(ctx context.Context, tree string, env map[string]string, args ...string) (string, error) {
	return archiveOK(ctx, tree, env, 2*time.Minute, nil, args...)
}

// treeScan records nested repositories found while scanning a worktree.
type treeScan struct {
	embedded  []string
	entries   int
	truncated bool
}

// walk recursively searches an ignored directory for nested .git entries without following symlinks.
func (s *treeScan) walk(tree, start string) {
	stack := []string{start}
	opaqueNames := opaque()
	for len(stack) > 0 && !s.truncated {
		rel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := os.ReadDir(filepath.Join(tree, rel))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if s.entries++; s.entries > scanEntries {
				s.truncated = true
				return
			}
			if entry.Name() == ".git" {
				s.embedded = append(s.embedded, rel)
				continue
			}
			if entry.IsDir() && !opaqueNames[entry.Name()] {
				stack = append(stack, rel+"/"+entry.Name())
			}
		}
	}
}

// ignored lists ignored paths in tree, falling back to git status if ls-files fails.
func ignored(ctx context.Context, tree string, env map[string]string) ([]string, error) {
	out, err := checkGit(ctx, tree, env, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory", "-z")
	if err == nil {
		var paths []string
		for _, path := range strings.Split(out, "\x00") {
			if path != "" {
				paths = append(paths, path)
			}
		}
		return paths, nil
	}
	if _, ok := errors.AsType[*ArchiveError](err); !ok {
		return nil, err
	}
	out, err = checkGit(ctx, tree, env, "status", "--porcelain", "-z", "--ignored=traditional", "--untracked-files=normal", "--no-renames")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range strings.Split(out, "\x00") {
		if path, ok := strings.CutPrefix(entry, "!! "); ok {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// scanTree finds nested git repositories in tree (both untracked and ignored directories).
func scanTree(ctx context.Context, tree string) (*treeScan, error) {
	env, err := checkEnv(ctx, tree)
	if err != nil {
		return nil, err
	}
	s := &treeScan{}
	others, err := checkGit(ctx, tree, env, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	for _, path := range strings.Split(others, "\x00") {
		if strings.HasSuffix(path, "/") {
			s.embedded = append(s.embedded, strings.TrimRight(path, "/"))
		}
	}
	paths, err := ignored(ctx, tree, env)
	if err != nil {
		return nil, err
	}
	opaqueNames := opaque()
	for _, rel := range paths {
		clean := strings.TrimRight(rel, "/")
		path := filepath.Join(tree, clean)
		info, err := os.Lstat(path)
		if !strings.HasSuffix(rel, "/") || err == nil && info.Mode()&os.ModeSymlink != 0 || opaqueNames[clean[strings.LastIndex(clean, "/")+1:]] {
			continue
		}
		if fsx.Exists(filepath.Join(path, ".git")) {
			s.embedded = append(s.embedded, clean)
			continue
		}
		if s.walk(tree, clean); s.truncated {
			break
		}
	}
	return s, nil
}

// lower reports whether s contains at least one cased rune and no uppercase or titlecase runes.
func lower(s string) bool {
	cased := false
	for _, r := range s {
		if unicode.IsUpper(r) || unicode.IsTitle(r) {
			return false
		}
		cased = cased || unicode.IsLower(r)
	}
	return cased
}

// blobHash computes the git blob hash for data, either raw or through repo filters.
func blobHash(ctx context.Context, tree string, env map[string]string, data []byte, rel string, raw bool) string {
	args := []string{"hash-object", "--stdin", "--path=" + rel}
	if raw {
		args = []string{"hash-object", "--stdin", "--no-filters"}
	}
	result, err := archiveRun(ctx, tree, env, time.Minute, data, args...)
	if err != nil || result.Code != 0 {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}

// hiddenEdits returns files marked skip-worktree or assume-unchanged with on-disk content differing from the index.
func hiddenEdits(ctx context.Context, tree string, env map[string]string) ([]string, error) {
	if env == nil {
		var err error
		if env, err = checkEnv(ctx, tree); err != nil {
			return nil, err
		}
	}
	out, err := checkGit(ctx, tree, env, "ls-files", "-v", "-s", "-z")
	if err != nil {
		return nil, err
	}
	type flagged struct{ rel, mode, sha string }
	var edits []string
	var present []flagged
	for _, record := range strings.Split(out, "\x00") {
		meta, rel, _ := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if rel == "" || len(fields) != 4 || fields[0] != "S" && !lower(fields[0]) {
			continue
		}
		if !fsx.Lexists(filepath.Join(tree, rel)) {
			if fields[0] != "S" {
				edits = append(edits, rel)
			}
			continue
		}
		present = append(present, flagged{rel, fields[1], fields[2]})
	}
	for _, f := range present {
		path := filepath.Join(tree, f.rel)
		info, err := os.Lstat(path)
		link := err == nil && info.Mode()&os.ModeSymlink != 0
		var data []byte
		switch {
		case f.mode == "120000" && link:
			target, err := os.Readlink(path)
			if err != nil {
				return nil, err
			}
			data = []byte(target)
		case f.mode != "120000" && !link && err == nil && info.Mode().IsRegular():
			if data, err = os.ReadFile(path); err != nil {
				return nil, err
			}
		default:
			edits = append(edits, f.rel)
			continue
		}
		if blobHash(ctx, tree, env, data, f.rel, true) != f.sha && blobHash(ctx, tree, env, data, f.rel, false) != f.sha {
			edits = append(edits, f.rel)
		}
	}
	return edits, nil
}

// privateRefs returns worktree-local refs pointing to commits unreachable from any branch, tag, remote, or archive.
func privateRefs(ctx context.Context, tree string) ([]string, error) {
	env, err := checkEnv(ctx, tree)
	if err != nil {
		return nil, err
	}
	out, err := checkGit(ctx, tree, env, append([]string{"for-each-ref", "--format=%(refname)%00%(objectname)"}, ownRefs...)...)
	if err != nil {
		return nil, err
	}
	var private []string
	for line := range strings.Lines(out) {
		name, sha, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "\x00")
		if sha == "" {
			continue
		}
		reached, err := checkGit(ctx, tree, env, "rev-list", "--max-count=1", sha, "--not", "--branches", "--tags", "--remotes",
			"--glob="+ArchivePrefix+"*")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(reached) != "" {
			private = append(private, name)
		}
	}
	return private, nil
}

// Blocker checks whether removing tree would lose submodules, nested repositories, private refs, or oversized untracked files.
func Blocker(ctx context.Context, tree string, skipped []Skipped, gitlinks bool) *RemovalBlock {
	unsure := func(err error) *RemovalBlock {
		return &RemovalBlock{KeepUnarchivable, "cannot verify safe removal: " + strings.TrimRight(err.Error(), ".")}
	}
	why, err := SubmoduleWork(ctx, tree, gitlinks)
	if err != nil {
		return unsure(err)
	}
	if why != "" {
		return &RemovalBlock{KeepSubmoduleWork, why}
	}
	s, err := scanTree(ctx, tree)
	if err != nil {
		return unsure(err)
	}
	if len(s.embedded) > 0 {
		return &RemovalBlock{KeepUnarchivable, fmt.Sprintf("contains nested repository %s, which cannot be archived", s.embedded[0])}
	}
	if s.truncated {
		return &RemovalBlock{KeepUnarchivable, fmt.Sprintf("exceeds %s ignored entries, cannot rule out a nested repository", strs.Number(scanEntries))}
	}
	refs, err := privateRefs(ctx, tree)
	if err != nil {
		return unsure(err)
	}
	if len(refs) > 0 {
		return &RemovalBlock{KeepWorktreeRefs, fmt.Sprintf("worktree ref %s contains commits not on any branch", strs.And(refs))}
	}
	if len(skipped) > 0 {
		var paths []string
		for _, s := range skipped {
			paths = append(paths, s.Path)
		}
		return &RemovalBlock{KeepLargeUntracked, "untracked files exceed the archive size limit: " + strs.And(paths)}
	}
	return nil
}

// Blocked checks whether removing clean tree would lose data.
func Blocked(tree string) *RemovalBlock { return Blocker(context.Background(), tree, nil, false) }
