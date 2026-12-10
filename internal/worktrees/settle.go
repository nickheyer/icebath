package worktrees

import (
	"cmp"
	"context"
	"encoding/json"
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

// discard removes tree, its uncommitted changes, and its branch.
func (w *Worktrees) discard(tree Tree, say func(string)) {
	w.Hooks().Release(tree.Path)
	quiet(tree.Repo, nil, 10*time.Second, "git worktree unlock failed (non-fatal)", "worktree", "unlock", tree.Path)
	quiet(tree.Repo, nil, time.Minute, "Failed to remove worktree", "worktree", "remove", tree.Path, "--force")
	if tree.Branch != "" && !fsx.IsDir(tree.Path) {
		quiet(tree.Repo, plain(), 10*time.Second, "Failed to delete branch "+tree.Branch, "branch", "-D", tree.Branch)
	}
	say("✓ Removed worktree " + tree.Path + " and discarded its changes.")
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
	w.Hooks().Release(tree.Path)
	quiet(tree.Repo, nil, 10*time.Second, "git worktree unlock failed (non-fatal)", "worktree", "unlock", tree.Path)
	quiet(tree.Repo, nil, 15*time.Second, "Failed to remove worktree", "worktree", "remove", tree.Path, "--force")
	quiet(tree.Repo, nil, 10*time.Second, "Failed to delete branch "+tree.Branch, "branch", "-D", tree.Branch)
	say("✓ Removed worktree " + tree.Path + ".")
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

// recorded returns the recorded Tree containing cwd, or nil if invalid or absent.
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
		if filepath.Dir(candidate) == candidate {
			return nil
		}
	}
}

// Recreate restores a missing recorded worktree for a resumed session and locks it.
func (w *Worktrees) Recreate(cfg *config.Config, cwd, session string) string {
	if cwd == "" || fsx.IsDir(cwd) {
		return ""
	}
	tree := recorded(cfg, cwd)
	if tree == nil {
		return ""
	}
	if fsx.Lexists(tree.Path) {
		return ""
	}
	ctx := context.Background()
	env := repoEnv(ctx, tree.Repo)
	if env == nil {
		return ""
	}
	quiet(tree.Repo, env, 15*time.Second, "", "worktree", "prune")
	if err := os.MkdirAll(filepath.Dir(tree.Path), 0o777); err != nil {
		log.Warn().Err(err).Msg("could not recreate worktree " + tree.Path)
		return ""
	}
	args := []string{"worktree", "add", tree.Path, "-b", tree.Branch, "HEAD"}
	if result, err := run(ctx, tree.Repo, nil, 0, "rev-parse", "--verify", "--quiet", "refs/heads/"+tree.Branch); err == nil && result.Code == 0 {
		args = []string{"worktree", "add", tree.Path, tree.Branch}
	}
	result, err := run(ctx, tree.Repo, env, 2*time.Minute, args...)
	if err != nil {
		log.Warn().Err(err).Msg("could not recreate worktree " + tree.Path)
		return ""
	}
	if result.Code != 0 {
		log.Warn().Str("error", strings.TrimSpace(result.Stderr)).Msg("could not recreate worktree " + tree.Path)
		return ""
	}
	copyIncludes(tree.Repo, tree.Path)
	if session == "" {
		session = w.latest(tree.Path)
	}
	if session != "" {
		w.Retain(tree.Repo, tree.Path, session)
	}
	log.Info().Str("tree", tree.Path).Msg("Recreated missing worktree for resumed session")
	return tree.Path
}
