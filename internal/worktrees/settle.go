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

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// User exit actions for a worktree.
const (
	ExitKeep    = "keep"
	ExitArchive = "archive"
	ExitDiscard = "discard"
)

// State returns "dirty", "unpushed", or "" for a worktree.
func State(tree Tree) string {
	if !fsx.IsDir(tree.Path) {
		return ""
	}
	if Dirty(tree.Path, tree.Repo, 10*time.Second) {
		return "dirty"
	}
	if Unpushed(tree.Path, 10*time.Second) {
		return "unpushed"
	}
	return ""
}

// remove unlocks tree and removes it together with its uncommitted changes. It returns "" once the tree is gone, and otherwise why
// git kept it.
func (w *Worktrees) remove(tree Tree, timeout time.Duration) string {
	w.Hooks().Release(tree.Path)
	quiet(tree.Repo, nil, 10*time.Second, "git worktree unlock failed (non-fatal)", "worktree", "unlock", tree.Path)
	removed, err := run(context.Background(), tree.Repo, nil, timeout, "worktree", "remove", "--force", "--", tree.Path)
	switch {
	case err != nil:
		return strings.TrimRight(err.Error(), ".")
	case removed.Code != 0:
		return cmp.Or(strings.TrimRight(tail(removed.Stderr), "."), "git worktree remove failed")
	}
	return ""
}

// discard removes tree, its uncommitted changes, and its branch. The user chose to throw away the work the tree is on, so the branch
// goes with its commits while the tree is on it. A tree that moved to another branch says nothing about its own branch, which then
// goes only when another ref keeps its commits (see DropBranch).
func (w *Worktrees) discard(tree Tree, say func(string)) {
	ctx := context.Background()
	on := currentBranch(ctx, tree.Path, 10*time.Second)
	if failure := w.remove(tree, time.Minute); failure != "" {
		say("✗ Failed to remove worktree " + tree.Path + ": " + failure + ".")
		return
	}
	say("✓ Removed worktree " + tree.Path + " and discarded its changes.")
	switch {
	case tree.Branch == "":
	case on == tree.Branch && !protected()[on]:
		quiet(tree.Repo, plain(), 10*time.Second, "Failed to delete branch "+tree.Branch, "branch", "-D", "--", tree.Branch)
	default:
		if why := DropBranch(ctx, tree.Repo, tree.Branch); why != "" {
			say("  Kept branch " + tree.Branch + ", because " + why + ".")
		}
	}
}

// archive snapshots tree to a git ref and removes it unless blocked.
func (w *Worktrees) archive(cfg *config.Config, tree Tree, say func(string), exclude ...int) {
	say("Archiving " + tree.Path + "... Large worktrees may take a moment.")
	removal, err := w.ArchiveThenRemove(cfg, tree.Repo, tree.Path, "session exit", w.Settings(cfg).ArchiveMaxFileMB, true, nil, false, exclude...)
	if err != nil {
		say("✗ Failed to archive " + tree.Path + ", keeping worktree. " + strs.Full(cmp.Or(err.Error(), "Archive interrupted.")))
		return
	}
	if removal.Removed {
		say("✓ Archived worktree " + tree.Path + " to " + removal.Ref + " and removed it.")
	} else {
		say("✓ Archived worktree " + tree.Path + " to " + removal.Ref + ", but kept worktree: " + cmp.Or(removal.WhyKept, "unknown reason") + ".")
	}
	say("  Restore as " + removal.Ref[strings.LastIndex(removal.Ref, "/")+1:] + " in /worktree.")
}

// Settle applies choice to tree or removes it if clean, pushed, and unblocked.
func (w *Worktrees) Settle(cfg *config.Config, tree Tree, choice string, say func(string), exclude ...int) {
	if !fsx.Exists(tree.Path) {
		return
	}
	switch choice {
	case ExitArchive:
		w.archive(cfg, tree, say, exclude...)
		return
	case ExitDiscard:
		w.discard(tree, say)
		return
	}
	switch {
	case Dirty(tree.Path, tree.Repo, 10*time.Second):
		say("⚠ Kept worktree " + tree.Path + ": uncommitted changes.")
		return
	case Unpushed(tree.Path, 10*time.Second) && Shallow(context.Background(), tree.Repo, 10*time.Second):
		say("⚠ Kept worktree " + tree.Path + ": shallow clone prevents checking push state.")
		say("  The next `icebath -w` session will deepen the clone and clean up merged worktrees automatically.")
		return
	case Unpushed(tree.Path, 10*time.Second):
		say("⚠ Kept worktree " + tree.Path + ": unpushed commits.")
		say("  Remove manually with `git worktree remove --force " + tree.Path + "`.")
		return
	}
	if blocked := Blocked(tree.Path); blocked != nil {
		say("⚠ Kept worktree " + tree.Path + ": " + blocked.Reason + ".")
		return
	}
	if failure := w.remove(tree, 15*time.Second); failure != "" {
		say("⚠ Kept worktree " + tree.Path + ": " + failure + ".")
		return
	}
	say("✓ Removed worktree " + tree.Path + ".")
	// The checks above judged the commit the tree was on, which need not be on the tree's own branch, so the branch goes only when
	// another ref keeps every commit on it.
	if why := DropBranch(context.Background(), tree.Repo, tree.Branch); why != "" {
		say("  Kept branch " + tree.Branch + ", because " + why + ".")
	}
}

// Leave cleans up a launch worktree at exit if idle and unused, or locks it for the latest session and returns false.
func (w *Worktrees) Leave(cfg *config.Config, tree Tree, choice string, say func(string), exclude ...int) bool {
	if !fsx.IsDir(tree.Path) {
		return true
	}
	if choice == ExitArchive || choice == ExitDiscard {
		w.Settle(cfg, tree, choice, say, exclude...)
		if !fsx.IsDir(tree.Path) {
			return true
		}
	} else if !w.retained(context.Background(), tree.Path, true) && !StillInUse(tree.Path, 5*time.Second, exclude...) && w.served(tree.Path) == "" {
		w.Settle(cfg, tree, "", say, exclude...)
		if _, err := os.Lstat(tree.Path); os.IsNotExist(err) {
			return true
		}
	}
	if session := w.latest(tree.Path); session != "" {
		w.Retain(tree.Repo, tree.Path, session)
	}
	say("Kept worktree " + tree.Path + " for this session.")
	return false
}

// latest returns the most recently updated session ID inside tree, or empty.
func (w *Worktrees) latest(tree string) string {
	found, err := w.inside(context.Background(), tree)
	if err != nil || len(found) == 0 {
		return ""
	}
	newest := slices.MaxFunc(found, func(a, b *sessionsv1.Session) int { return a.GetUpdated().AsTime().Compare(b.GetUpdated().AsTime()) })
	return newest.GetId()
}

// Filename recording launch and session worktrees for recreation on resume.
const recordName = "worktrees.json"

// Maximum number of worktree records retained in worktrees.json.
const recordMax = 500

// recordPath returns the path to the profile's worktree record file.
func recordPath(cfg *config.Config) string { return filepath.Join(profileDir(cfg), recordName) }

// recordKey normalizes path for deduplication in worktrees.json.
func recordKey(path string) string {
	key := fsx.Resolved(path)
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key
}

// readRecord loads recorded worktrees, oldest first.
func readRecord(cfg *config.Config) []Tree {
	var saved struct {
		Trees []Tree `json:"trees"`
	}
	data, err := os.ReadFile(recordPath(cfg))
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return nil
	}
	return saved.Trees
}

// Record appends tree to worktrees.json and prunes entries for missing repositories.
func (w *Worktrees) Record(cfg *config.Config, tree Tree) {
	path := recordPath(cfg)
	release, err := fsx.Lock(context.Background(), path+".lock", 5*time.Second)
	if err != nil {
		log.Debug().Str("tree", tree.Path).Err(err).Msg("Worktree record failed")
		return
	}
	defer release()
	key := recordKey(tree.Path)
	var kept []Tree
	for _, entry := range readRecord(cfg) {
		if fsx.Exists(filepath.Join(entry.Repo, ".git")) && recordKey(entry.Path) != key {
			kept = append(kept, entry)
		}
	}
	kept = append(kept, Tree{Path: tree.Path, Branch: tree.Branch, Repo: tree.Repo})
	kept = kept[max(0, len(kept)-recordMax):]
	data, err := json.MarshalIndent(struct {
		Version int    `json:"version"`
		Trees   []Tree `json:"trees"`
	}{1, kept}, "", "  ")
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Str("tree", tree.Path).Err(err).Msg("Worktree record failed")
	}
}

// recorded returns the tree that cwd is or lies in when icebath may recreate it, or nil: a tree this profile recorded, or one git still
// registers (its folder deleted, as a tree another client made is). Either way it sits directly under its repository's .worktrees folder,
// the repository still exists, and its branch is known. The nearest recorded or registered folder decides.
func recorded(cfg *config.Config, cwd string) *Tree {
	trees := readRecord(cfg)
	for candidate := filepath.Clean(cwd); ; candidate = filepath.Dir(candidate) {
		at := slices.IndexFunc(trees, func(tree Tree) bool { return recordKey(tree.Path) == recordKey(candidate) })
		if at >= 0 {
			tree := trees[at]
			if _, err := os.Stat(filepath.Join(tree.Repo, ".git")); tree.Branch == "" || err != nil ||
				recordKey(filepath.Dir(tree.Path)) != recordKey(filepath.Join(tree.Repo, ".worktrees")) {
				return nil
			}
			return &tree
		}
		if repo := filepath.Dir(filepath.Dir(candidate)); filepath.Base(filepath.Dir(candidate)) == ".worktrees" &&
			fsx.Lexists(filepath.Join(repo, ".git")) {
			branch, _, _ := registration(repo, candidate)
			if branch == "" {
				return nil
			}
			return &Tree{Path: candidate, Branch: branch, Repo: repo}
		}
		if filepath.Dir(candidate) == candidate {
			return nil
		}
	}
}

// registration reports whether git still registers a worktree at tree, which it does until a prune even after the folder is deleted,
// and the branch it lists the tree on, "" for a tree on no branch. It returns an error when git could not list the worktrees.
func registration(repo, tree string) (string, bool, error) {
	ctx := context.Background()
	env := repoEnv(ctx, repo)
	if env == nil {
		return "", false, errors.New(FilterDiscoveryFailed)
	}
	result, err := run(ctx, repo, env, 15*time.Second, "worktree", "list", "--porcelain")
	if err != nil {
		return "", false, err
	}
	if result.Code != 0 {
		return "", false, errors.New("Git could not list the repository's worktrees: " + strs.Sentence(cmp.Or(tail(result.Stderr), "git worktree list failed")))
	}
	fields := strings.Split(result.Stdout, "\n")
	key := recordKey(tree)
	for at, field := range fields {
		listed, ok := strings.CutPrefix(strings.TrimRight(field, "\r"), "worktree ")
		if !ok || recordKey(listed) != key {
			continue
		}
		for _, attribute := range fields[at+1:] {
			attribute = strings.TrimRight(attribute, "\r")
			if attribute == "" {
				break
			}
			if branch, ok := strings.CutPrefix(attribute, "branch refs/heads/"); ok {
				return branch, true, nil
			}
		}
		return "", true, nil
	}
	return "", false, nil
}

// rebuildWait bounds how long a rebuild waits for another rebuild of the same tree, by this process or another on this computer.
const rebuildWait = 5 * time.Minute

// rebuildLock is the lock file beside tree that one rebuild of it holds at a time.
func rebuildLock(tree string) string {
	return filepath.Join(filepath.Dir(tree), "."+filepath.Base(tree)+".recreate.lock")
}

// rebuildStaging is the prefix of the folders beside tree that a rebuild checks the tree out in before moving it into place.
func rebuildStaging(tree string) string {
	return "." + filepath.Base(tree) + ".recreate-"
}

// Recreate restores the missing recorded worktree that cwd is or lies in, at the same path, on its branch when that survived and else
// on a new branch of the same name from the repository's current commit, and retains it for session (or the session that used it
// last). One rebuild of a tree runs at a time on this computer: a rebuild that waited for another finds the tree back and returns it.
// It returns the tree's path once it exists again, or "" when cwd exists, is not a tree icebath may recreate, or the rebuild failed.
func (w *Worktrees) Recreate(cfg *config.Config, cwd, session string) string {
	tree, _ := w.Rebuild(cfg, cwd, session, nil)
	return tree
}

// Rebuild is Recreate that also reports whether this call checked the tree out (false when another rebuild did while this one
// waited), and that first runs unmount with the tree's path, under the tree's rebuild lock while its folder is still missing, so
// whatever still holds the deleted folder, such as a container's bind mount, lets go of it before the new tree takes its place.
func (w *Worktrees) Rebuild(cfg *config.Config, cwd, session string, unmount func(tree string)) (string, bool) {
	if cwd == "" || fsx.IsDir(cwd) {
		return "", false
	}
	tree := recorded(cfg, cwd)
	if tree == nil {
		return "", false
	}
	if fsx.Lexists(tree.Path) {
		// A file, or a folder that appeared since: it is never overwritten.
		return "", false
	}
	ctx := context.Background()
	env := repoEnv(ctx, tree.Repo)
	if env == nil {
		return "", false
	}
	if err := os.MkdirAll(filepath.Dir(tree.Path), 0o777); err != nil {
		log.Warn().Err(err).Msg("could not recreate worktree " + tree.Path)
		return "", false
	}
	release, err := fsx.Lock(ctx, rebuildLock(tree.Path), rebuildWait)
	if err != nil {
		log.Warn().Str("tree", tree.Path).Err(err).Msg("Worktree rebuild not attempted because another rebuild of it is still running")
		return "", false
	}
	defer release()
	rebuilt := !fsx.IsDir(tree.Path)
	if rebuilt {
		if fsx.Lexists(tree.Path) {
			return "", false
		}
		if unmount != nil {
			unmount(tree.Path)
		}
		branch := rebuild(ctx, *tree, env)
		if branch == "" {
			return "", false
		}
		// The branch the tree is on now, so a later rebuild restores this branch's commits.
		w.Record(cfg, Tree{Path: tree.Path, Branch: branch, Repo: tree.Repo})
		log.Info().Str("tree", tree.Path).Str("branch", branch).Msg("Recreated missing worktree for resumed session")
	}
	if session == "" {
		session = w.latest(tree.Path)
	}
	if session != "" {
		w.Retain(tree.Repo, tree.Path, session)
	}
	return tree.Path, rebuilt
}

// rebuild clears what the deleted tree left in git and checks it out again, returning the branch it is on, or "" when it failed. The
// caller holds the tree's rebuild lock.
func rebuild(ctx context.Context, tree Tree, env map[string]string) string {
	// A deleted tree keeps its admin entry, locked when it was retained for a session: unlock it so the prune drops it and the path can
	// be added again.
	quiet(tree.Repo, env, 15*time.Second, "", "worktree", "unlock", tree.Path)
	// A staging checkout an interrupted rebuild left still holds the branch: it is dropped (the branch stays), or this rebuild would fall
	// back to a fresh branch without the branch's commits.
	if entries, err := os.ReadDir(filepath.Dir(tree.Path)); err == nil {
		prefix := rebuildStaging(tree.Path)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), prefix) {
				quiet(tree.Repo, env, time.Minute, "", "worktree", "remove", "--force", "--", filepath.Join(filepath.Dir(tree.Path), entry.Name()))
			}
		}
	}
	quiet(tree.Repo, env, 15*time.Second, "", "worktree", "prune")
	return addTree(ctx, tree, env)
}

// addTree checks tree out on its branch, or on a fresh branch from the current commit when that branch is checked out in another tree,
// and returns the branch used, or "" when it failed. The checkout is made beside the tree and moved into place, so another session in
// the same folder never sees a half-written one.
func addTree(ctx context.Context, tree Tree, env map[string]string) string {
	staging := filepath.Join(filepath.Dir(tree.Path), rebuildStaging(tree.Path)+strs.Random(3))
	first := []string{"-b", tree.Branch, "HEAD"}
	if result, err := run(ctx, tree.Repo, env, 15*time.Second, "rev-parse", "--verify", "--quiet", "refs/heads/"+tree.Branch); err == nil &&
		result.Code == 0 {
		first = []string{tree.Branch}
	}
	fresh := tree.Branch + "-" + strs.Random(3)
	attempts := []struct {
		branch string
		args   []string
	}{{tree.Branch, first}, {fresh, []string{"-b", fresh, "HEAD"}}}
	used, failure := "", ""
	for _, attempt := range attempts {
		result, err := run(ctx, tree.Repo, env, 2*time.Minute, append([]string{"worktree", "add", staging}, attempt.args...)...)
		switch {
		case err != nil:
			failure = err.Error()
		case result.Code != 0:
			failure = strings.TrimSpace(result.Stderr)
		default:
			used = attempt.branch
		}
		if used != "" {
			break
		}
	}
	if used == "" {
		log.Warn().Str("error", failure).Msg("could not recreate worktree " + tree.Path)
		return ""
	}
	copyIncludes(tree.Repo, staging)
	moved, err := run(ctx, tree.Repo, env, time.Minute, "worktree", "move", staging, tree.Path)
	if err == nil && moved.Code != 0 {
		err = errors.New(strings.TrimSpace(moved.Stderr))
	}
	if err != nil {
		// The folder may have appeared meanwhile: it is left alone, and the staging checkout (not its branch) is dropped.
		log.Warn().Err(err).Msg("could not move recreated worktree into " + tree.Path)
		quiet(tree.Repo, env, time.Minute, "", "worktree", "remove", "--force", "--", staging)
		return ""
	}
	return used
}
