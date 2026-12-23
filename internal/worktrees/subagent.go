package worktrees

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
)

// Timeout for each git operation on a subagent worktree.
const subagentGit = 30 * time.Second

// Subagent creates an isolated worktree at .worktrees/subagent-<id> on branch icebath-subagent/subagent-<id>, returning nil on failure.
// A folder or branch of that name that already exists is left alone, and the tree gets the name with a random suffix.
// The repository is recorded in the server's active profile, and SubagentFor records it in the subagent's own profile.
func (w *Worktrees) Subagent(ctx context.Context, cwd, id string) *Tree {
	return w.SubagentFor(ctx, w.config, cwd, id)
}

// SubagentFor creates a subagent worktree like Subagent and records its repository in cfg's profile, so only that profile's
// periodic upkeep visits it.
func (w *Worktrees) SubagentFor(ctx context.Context, cfg *config.Config, cwd, id string) *Tree {
	repo := git.Root(ctx, cwd, nil)
	if repo == "" {
		return nil
	}
	if id == "" {
		id = strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	name := "subagent-" + strings.ReplaceAll(id, "/", "-")
	// Fallback log message when worktree creation fails
	const unmade = "Failed to create subagent worktree, falling back to parent directory"
	if err := os.MkdirAll(filepath.Join(repo, ".worktrees"), 0o755); err != nil {
		log.Warn().Err(err).Str("tree", name).Msg(unmade)
		return nil
	}
	ignoreTrees(repo)
	// Run uncanceled so an interrupted git worktree add does not leave partial state.
	steps := context.WithoutCancel(ctx)
	base := headOf(steps, repo, subagentGit)
	if base == "" {
		log.Warn().Str("tree", name).Str("why", "the repository has no commit to branch from").Msg(unmade)
		return nil
	}
	env := repoEnv(steps, repo)
	if env == nil {
		log.Warn().Str("tree", name).Str("why", "the repository's filters could not be read").Msg(unmade)
		return nil
	}
	// Claims an unused directory and branch so a new subagent never collides with or cleans up an earlier subagent's worktree or branch.
	path, branch, err := claim(steps, repo, name, "icebath-subagent/")
	if err != nil {
		log.Warn().Err(err).Str("tree", name).Msg(unmade)
		return nil
	}
	result, err := run(steps, repo, env, subagentGit, "worktree", "add", "-b", branch, "--", path, base)
	if err != nil {
		cleanupFailedAdd(repo, path, branch, base)
		log.Warn().Err(err).Str("path", path).Msg(unmade)
		return nil
	}
	if result.Code != 0 {
		cleanupFailedAdd(repo, path, branch, base)
		log.Warn().Str("path", path).Str("git", strings.TrimSpace(result.Stderr)).Msg(unmade)
		return nil
	}
	reason := w.processLock(false)
	if _, err := run(steps, repo, nil, 10*time.Second, "worktree", "lock", "--reason", reason, path); err != nil {
		log.Debug().Err(err).Msg("git worktree lock failed (non-fatal)")
	}
	log.Info().Str("path", path).Str("branch", branch).Msg("Created subagent worktree")
	w.Remember(cfg, repo)
	w.Hooks().Recorded(ctx, repo)
	return &Tree{Path: path, Branch: branch, Repo: repo, Base: base}
}

// Leftover summarizes commits, dirty state, and cleanup status for a finished subagent worktree.
type Leftover struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	Commits int    `json:"commits"`
	Dirty   bool   `json:"dirty"`
	Pruned  bool   `json:"pruned"`
	Archive string `json:"archive,omitempty"`
	// True if git inspection failed so zero counts are not trusted as clean
	Failed bool   `json:"inspection_failed,omitempty"`
	Note   string `json:"note,omitempty"`
}

// unproven marks l as failed inspection and preserves the worktree and branch for manual review.
func (l *Leftover) unproven(reason, unmeasured string) Leftover {
	l.Failed = true
	l.Note = fmt.Sprintf("git inspection failed (%s): %s unknown, not proven zero or clean. The worktree and branch were kept, so inspect %s "+
		"(branch %s) before assuming no work.", reason, unmeasured, l.Path, l.Branch)
	log.Warn().Str("path", l.Path).Str("branch", l.Branch).Str("why", reason).Msg("Failed to inspect subagent worktree, preserving worktree and branch for review")
	return *l
}

// FinishSubagent cleans up a finished subagent worktree, removing clean empty ones and archiving dirty ones per config.
func (w *Worktrees) FinishSubagent(cfg *config.Config, tree Tree) Leftover {
	l, proven := inspectSubagent(tree)
	if !proven {
		return l
	}
	ctx := context.Background()
	if l.Commits != 0 || l.Dirty {
		return w.archiveSubagent(cfg, tree, l)
	}
	repo := cmp.Or(tree.Repo, tree.Path)
	if blocked := Blocked(tree.Path); blocked != nil {
		l.Note = fmt.Sprintf("Worktree kept at %s: %s.", tree.Path, blocked.Reason)
		return l
	}
	w.Hooks().Release(tree.Path)
	quiet(repo, nil, 10*time.Second, "git worktree unlock failed (non-fatal)", "worktree", "unlock", tree.Path)
	const kept = "Failed to remove unused subagent worktree, keeping it"
	removed, err := run(ctx, repo, nil, subagentGit, "worktree", "remove", "--force", "--", tree.Path)
	switch {
	case err != nil:
		log.Debug().Err(err).Str("path", tree.Path).Msg(kept)
	case removed.Code == 0:
		l.Pruned = true
		log.Info().Str("path", tree.Path).Msg("Removed unused subagent worktree")
		// Deletes the unused branch only if it still points at the initial base commit.
		if gone, why := deleteAt(ctx, repo, tree.Branch, tree.Base, subagentGit); !gone {
			log.Debug().Str("branch", tree.Branch).Msg("Did not delete unused subagent branch because " + why)
		}
	default:
		log.Debug().Str("path", tree.Path).Str("git", strings.TrimSpace(removed.Stderr)).Msg(kept)
	}
	return l
}

// archiveSubagent snapshots a dirty or committed subagent worktree to an archive ref and removes it unless configured otherwise or in use.
func (w *Worktrees) archiveSubagent(cfg *config.Config, tree Tree, l Leftover) Leftover {
	settings := w.Settings(cfg)
	if !settings.ArchiveDirty {
		return l
	}
	if len(Live([]string{tree.Path}, os.Getpid())[tree.Path]) > 0 {
		log.Info().Str("path", tree.Path).Msg("Keeping subagent worktree because a process is still using it")
		return l
	}
	removal, err := w.ArchiveThenRemove(cfg, cmp.Or(tree.Repo, tree.Path), tree.Path, "subagent finished", settings.ArchiveMaxFileMB, true, nil, true, os.Getpid())
	if err != nil {
		log.Warn().Err(err).Str("path", tree.Path).Msg("Failed to archive subagent worktree, keeping it")
		return l
	}
	l.Archive, l.Pruned = removal.Ref, removal.Removed
	if removal.Removed {
		short := removal.Ref[strings.LastIndex(removal.Ref, "/")+1:]
		l.Note = fmt.Sprintf("Archived worktree to %s and removed it, keeping branch %s. Restore the full tree (including uncommitted edits) "+
			"as %s in /worktree.", removal.Ref, tree.Branch, short)
	} else {
		l.Note = fmt.Sprintf("Worktree archived to %s but kept at %s (%s). Branch %s kept.", removal.Ref, tree.Path, removal.WhyKept, tree.Branch)
	}
	return l
}

// SubagentNote returns instructions appended to a subagent's system prompt explaining its isolated worktree.
func (t Tree) SubagentNote() string {
	return "\n\n[WORKTREE ISOLATION] You are working in an isolated git worktree at: " + t.Path + "\n" +
		"Your dedicated branch is: " + t.Branch + "\n" +
		"All file edits and shell commands must happen inside this worktree directory (your terminal already starts there). Do NOT cd to the main " +
		"repository checkout. Commit your changes to your branch when done. The parent agent will review and merge your branch. If you do not " +
		"commit anything and the tree is clean, the worktree is discarded automatically. Otherwise it is archived, so it can be restored, and removed " +
		"when you finish."
}
