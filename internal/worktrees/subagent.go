package worktrees

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest one git step of a subagent's tree may take
const subagentGit = 30 * time.Second

// Tree a subagent works in apart from the checkout of the agent that delegated to it: .worktrees/subagent-<id> of the checkout's repository
// on a branch icebath-subagent/subagent-<id> off its HEAD; nil outside git or when it could not be made
func (w *Worktrees) Subagent(ctx context.Context, cwd, id string) *Tree {
	repo := git.Root(ctx, cwd, nil)
	if repo == "" {
		return nil
	}
	if id == "" {
		id = strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	name := "subagent-" + strings.ReplaceAll(id, "/", "-")
	branch := "icebath-subagent/" + name
	path := filepath.Join(repo, ".worktrees", name)
	// What a subagent whose tree could not be made does instead
	const unmade = "The worktree of a subagent could not be made, so it works where its agent does"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Warn().Err(err).Str("path", path).Msg(unmade)
		return nil
	}
	ignoreTrees(repo)
	// The tree is made to its end however the caller fares, as an add stopped partway leaves its folder and locks behind
	steps := context.WithoutCancel(ctx)
	base, _, err := output(steps, repo, subagentGit, "rev-parse", "HEAD")
	if err != nil {
		log.Warn().Err(err).Str("path", path).Msg(unmade)
		return nil
	}
	env := repoEnv(steps, repo)
	if env == nil {
		log.Warn().Str("path", path).Str("why", "the filters of the repository could not be read").Msg(unmade)
		return nil
	}
	result, err := run(steps, repo, env, subagentGit, "worktree", "add", path, "-b", branch, "HEAD")
	if err != nil {
		log.Warn().Err(err).Str("path", path).Msg(unmade)
		return nil
	}
	if result.Code != 0 {
		log.Warn().Str("path", path).Str("git", strings.TrimSpace(result.Stderr)).Msg(unmade)
		return nil
	}
	log.Info().Str("path", path).Str("branch", branch).Msg("Made the worktree of a subagent")
	w.Hooks().Recorded(ctx, repo)
	return &Tree{Path: path, Branch: branch, Repo: repo, Base: base}
}

// What a subagent left in its tree once it finished: the commits it made, whether the tree holds uncommitted work, and whether the tree
// was removed, archived first when it held work
type Leftover struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	Commits int    `json:"commits"`
	Dirty   bool   `json:"dirty"`
	Pruned  bool   `json:"pruned"`
	Archive string `json:"archive,omitempty"`
	// What git could not tell, so the zero counts are no proof the subagent did nothing
	Failed bool   `json:"inspection_failed,omitempty"`
	Note   string `json:"note,omitempty"`
}

// Marks the leftover uninspected, so the agent never reads its zero counts as no work, the tree and branch kept for review
func (l *Leftover) unproven(reason, unmeasured string) Leftover {
	l.Failed = true
	l.Note = fmt.Sprintf("git inspection failed (%s): %s unknown, not proven zero or clean. The worktree and branch were kept, so inspect %s "+
		"(branch %s) before assuming no work.", reason, unmeasured, l.Path, l.Branch)
	log.Warn().Str("path", l.Path).Str("branch", l.Branch).Str("why", reason).Msg("git could not tell what a subagent left in its " +
		"worktree, so the tree and its branch are kept to be looked at")
	return *l
}

// Inspects a finished subagent's tree: an empty clean one is removed with its branch, one holding work archived and removed with its
// branch kept, as the profile's settings allow
func (w *Worktrees) FinishSubagent(cfg *config.Config, tree Tree) Leftover {
	l := Leftover{Path: tree.Path, Branch: tree.Branch}
	if tree.Path == "" || !fsx.IsDir(tree.Path) {
		l.Pruned = true
		return l
	}
	if tree.Base == "" {
		return l.unproven("no base commit recorded, so the commits can't be counted", "commits")
	}
	ctx := context.Background()
	env := repoEnv(ctx, tree.Path)
	if env == nil {
		return l.unproven("filter discovery failed", "dirty")
	}
	var failed, unmeasured []string
	for _, probe := range []struct {
		field, label string
		args         []string
	}{
		{"commits", "rev-list", []string{"rev-list", "--count", tree.Base + "..HEAD"}},
		{"dirty", "status", []string{"status", "--porcelain", "--untracked-files=normal"}},
	} {
		result, err := run(ctx, tree.Path, env, subagentGit, probe.args...)
		if err != nil {
			return l.unproven(fmt.Sprintf("git %s could not run: %v", probe.label, err), "commits/dirty")
		}
		if result.Code != 0 {
			failed = append(failed, fmt.Sprintf("%s exit %d: %s", probe.label, result.Code, strs.Head(strings.TrimSpace(result.Stderr), 200)))
			unmeasured = append(unmeasured, probe.field)
			continue
		}
		out := strings.TrimSpace(result.Stdout)
		if probe.field == "dirty" {
			l.Dirty = out != ""
			continue
		}
		if out != "" {
			n, err := strconv.Atoi(out)
			if err != nil {
				return l.unproven(fmt.Sprintf("git rev-list printed %s where a commit count was expected", out), "commits/dirty")
			}
			l.Commits = n
		}
	}
	if len(failed) > 0 {
		return l.unproven(strings.Join(failed, ", "), strings.Join(unmeasured, "/"))
	}
	if !l.Dirty {
		edits, err := hiddenEdits(ctx, tree.Path, nil)
		if err != nil {
			return l.unproven(fmt.Sprintf("index flag probe failed: %v", err), "dirty")
		}
		l.Dirty = len(edits) > 0
	}
	if l.Commits != 0 || l.Dirty {
		return w.archiveSubagent(cfg, tree, l)
	}
	repo := cmp.Or(tree.Repo, tree.Path)
	if blocked := Blocked(tree.Path); blocked != nil {
		l.Note = fmt.Sprintf("Worktree kept at %s: %s.", tree.Path, blocked.Reason)
		return l
	}
	w.Hooks().Release(tree.Path)
	// What becomes of a tree that could not be removed
	const kept = "The worktree of a subagent that left no work could not be removed, so it is kept"
	removed, err := run(ctx, repo, nil, subagentGit, "worktree", "remove", "--force", tree.Path)
	switch {
	case err != nil:
		log.Debug().Err(err).Str("path", tree.Path).Msg(kept)
	case removed.Code == 0:
		if _, err := run(ctx, repo, nil, subagentGit, "branch", "-D", tree.Branch); err != nil {
			log.Debug().Err(err).Str("branch", tree.Branch).Msg("The branch of a subagent that left no work could not be deleted")
			return l
		}
		l.Pruned = true
		log.Info().Str("path", tree.Path).Msg("Removed the worktree of a subagent that left no work")
	default:
		log.Debug().Str("path", tree.Path).Str("git", strings.TrimSpace(removed.Stderr)).Msg(kept)
	}
	return l
}

// Snapshots a finished tree holding work into an archive ref and removes it, its branch kept, unless the settings keep such trees or a
// process still works in it
func (w *Worktrees) archiveSubagent(cfg *config.Config, tree Tree, l Leftover) Leftover {
	settings := w.Settings(cfg)
	if !settings.ArchiveDirty {
		return l
	}
	if len(Live([]string{tree.Path}, os.Getpid())[tree.Path]) > 0 {
		log.Info().Str("path", tree.Path).Msg("Kept the worktree of a subagent, as a process still works in it")
		return l
	}
	removal, err := w.ArchiveThenRemove(cfg, cmp.Or(tree.Repo, tree.Path), tree.Path, "subagent finished", settings.ArchiveMaxFileMB, false, nil, true, os.Getpid())
	if err != nil {
		log.Warn().Err(err).Str("path", tree.Path).Msg("The worktree of a subagent could not be archived, so it is kept")
		return l
	}
	l.Archive, l.Pruned = removal.Ref, removal.Removed
	if removal.Removed {
		short := removal.Ref[strings.LastIndex(removal.Ref, "/")+1:]
		l.Note = fmt.Sprintf("Archived the worktree to %s and removed it, keeping the branch %s. Bring the whole tree back, uncommitted edits "+
			"too, as %s in /worktree.", removal.Ref, tree.Branch, short)
	} else {
		l.Note = fmt.Sprintf("Worktree archived to %s but kept at %s (%s); branch %s kept.", removal.Ref, tree.Path, removal.WhyKept, tree.Branch)
	}
	return l
}

// What the subagent is told of the tree it works in
func (t Tree) SubagentNote() string {
	return "\n\n[WORKTREE ISOLATION] You are working in an isolated git worktree at: " + t.Path + "\n" +
		"Your dedicated branch is: " + t.Branch + "\n" +
		"All file edits and shell commands must happen inside this worktree directory (your terminal already starts there). Do NOT cd to the main " +
		"repository checkout. Commit your changes to your branch when done. The parent agent will review and merge your branch. If you make no " +
		"commits and leave the tree clean, the worktree is discarded automatically. Otherwise it is archived, so it can be restored, and removed " +
		"when you finish."
}
