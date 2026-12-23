package board

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Ephemeral workspace warning logged once per machine on first scratch workspace use.
const scratchTip = "scratch workspaces are ephemeral: they're deleted when the task completes. Use /kanban create --workspace worktree " +
	"(git worktree) or --workspace dir:/abs/path (existing dir) to preserve worker output."

// Prepare provisions and persists the workspace directory or git worktree for a claimed task.
func (s *Store) Prepare(ctx context.Context, task Task) (Workspace, error) {
	var workspace Workspace
	var err error
	switch kind := cmp.Or(task.Workspace.Kind, Scratch); kind {
	case Worktree:
		workspace, err = s.worktree(ctx, s.settings(task.Assignee), task)
	case Scratch, Dir:
		if workspace, err = s.folderOf(task, kind); err == nil {
			err = os.MkdirAll(workspace.Path, 0o777)
		}
	default:
		err = fmt.Errorf("Task %s has workspace kind %s, which is not scratch, dir, or worktree.", task.ID, kind)
	}
	if err != nil {
		return Workspace{}, err
	}
	// Update workspace fields only while this run still owns the task.
	err = s.write(ctx, func(t *tx) error {
		result, err := t.Exec(`UPDATE tasks SET workspace_kind = ?, workspace_path = ?, branch = ? WHERE id = ? AND status = ? `+
			`AND current_run IS ?`, workspace.Kind, workspace.Path, workspace.Branch, task.ID, Running, orNull(task.Run))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			now, err := t.task(task.ID)
			if err != nil {
				return err
			}
			return moved(now, task.Run, "prepare workspace")
		}
		return nil
	})
	if err != nil {
		return Workspace{}, err
	}
	if workspace.Kind == Scratch {
		s.tip(ctx, task.ID)
	}
	return workspace, nil
}

// folderOf resolves a scratch or dir workspace path, defaulting blank scratch paths to the board's workspaces directory.
func (s *Store) folderOf(task Task, kind string) (Workspace, error) {
	path := strings.TrimSpace(task.Workspace.Path)
	switch {
	case path == "" && kind == Scratch:
		return Workspace{Kind: Scratch, Path: filepath.Join(s.workspaces(), task.ID), Branch: task.Workspace.Branch}, nil
	case path == "":
		return Workspace{}, fmt.Errorf("Task %s uses a dir workspace without a path. Set a path with /kanban workspace %s "+
			"dir:<absolute path>.", task.ID, task.ID)
	}
	expanded := fsx.ExpandHome(path)
	if !filepath.IsAbs(expanded) {
		return Workspace{}, fmt.Errorf("Task %s workspace path %s is not absolute. Set an absolute path with /kanban workspace %s "+
			"%s:<absolute path>.", task.ID, path, task.ID, kind)
	}
	return Workspace{Kind: kind, Path: filepath.Clean(expanded), Branch: task.Workspace.Branch}, nil
}

// worktree resolves or creates a git worktree and branch for a worktree task.
func (s *Store) worktree(ctx context.Context, cfg *config.Config, task Task) (Workspace, error) {
	branch := cmp.Or(strings.TrimSpace(task.Workspace.Branch), "wt/"+task.ID)
	// Reject leading dashes because git interprets them as flags.
	if strings.HasPrefix(branch, "-") {
		return Workspace{}, fmt.Errorf("Task %s branch %s cannot start with a dash. Set another with /kanban workspace %s "+
			"worktree --branch <branch>.", task.ID, branch, task.ID)
	}
	path := strings.TrimSpace(task.Workspace.Path)
	if path == "" && task.Project != "" {
		// Resolve project-linked tasks without an explicit path via the project's repository.
		repo, own, err := s.projectTree(ctx, cfg, task)
		if err != nil {
			return Workspace{}, err
		}
		if repo != "" {
			return s.anchored(ctx, cfg, repo, task.ID, own)
		}
	}
	if path == "" {
		board, err := s.boards.Board(s.slug)
		if err != nil {
			return Workspace{}, err
		}
		workdir := strings.TrimSpace(board.Workdir)
		if workdir == "" {
			return Workspace{}, fmt.Errorf("Task %s uses a git worktree without a repository, and board %s does not have a default repository. "+
				"Set a repository with /kanban boards workdir %s <git repository path> or /kanban workspace %s worktree:<absolute repository path>.",
				task.ID, s.slug, s.slug, task.ID)
		}
		anchor := fsx.ExpandHome(workdir)
		if !filepath.IsAbs(anchor) {
			return Workspace{}, fmt.Errorf("Default repository %s for board %s is not an absolute path. Set an absolute path with "+
				"/kanban boards workdir %s <git repository path>.", workdir, s.slug, s.slug)
		}
		repo := s.checkoutOf(ctx, cfg, anchor).top
		if repo == "" {
			return Workspace{}, fmt.Errorf("Task %s uses a git worktree, but board %s default repository %s is not a git repository. "+
				"Update it with /kanban boards workdir %s <git repository path>.", task.ID, s.slug, workdir, s.slug)
		}
		return s.anchored(ctx, cfg, repo, task.ID, branch)
	}
	requested := filepath.Clean(fsx.ExpandHome(path))
	if !filepath.IsAbs(requested) {
		return Workspace{}, fmt.Errorf("Task %s worktree path %s is not absolute. Set an absolute path with /kanban workspace %s "+
			"worktree:<absolute path>.", task.ID, path, task.ID)
	}
	resolved := fsx.Resolved(requested)
	if fsx.Exists(requested) {
		at := s.checkoutOf(ctx, cfg, requested)
		if at.linked() {
			actual := s.branchOf(ctx, cfg, requested)
			if actual == branch {
				return Workspace{Kind: Worktree, Path: resolved, Branch: actual}, nil
			}
			// If another branch is checked out at that path, create a dedicated worktree beside it.
			if root := s.repoAbove(ctx, cfg, filepath.Dir(requested)); root != "" {
				fallback := filepath.Join(root, ".worktrees", task.ID)
				if fsx.Resolved(fallback) != resolved {
					if err := s.ensureTree(ctx, cfg, root, fallback, branch); err != nil {
						return Workspace{}, err
					}
					return Workspace{Kind: Worktree, Path: fsx.Resolved(fallback), Branch: branch}, nil
				}
			}
			return Workspace{Kind: Worktree, Path: resolved, Branch: cmp.Or(actual, branch)}, nil
		}
		// A repository root path places the task worktree under .worktrees.
		if at.top != "" && at.top == resolved {
			return s.anchored(ctx, cfg, at.top, task.ID, branch)
		}
	}
	repo := s.repoAbove(ctx, cfg, filepath.Dir(requested))
	if repo == "" {
		return Workspace{}, fmt.Errorf("Task %s worktree path %s is not inside a git repository. Set a repository with /kanban workspace %s "+
			"worktree:<git repository path>.", task.ID, path, task.ID)
	}
	if err := s.ensureTree(ctx, cfg, repo, requested, branch); err != nil {
		return Workspace{}, err
	}
	return Workspace{Kind: Worktree, Path: requested, Branch: branch}, nil
}

// anchored creates a worktree under <repo>/.worktrees/<id>.
func (s *Store) anchored(ctx context.Context, cfg *config.Config, repo, id, branch string) (Workspace, error) {
	target := filepath.Join(repo, ".worktrees", id)
	if err := s.ensureTree(ctx, cfg, repo, target, branch); err != nil {
		return Workspace{}, err
	}
	return Workspace{Kind: Worktree, Path: target, Branch: branch}, nil
}

// ensureTree ensures target is a linked worktree of repo on branch, cleaning up on creation failure.
func (s *Store) ensureTree(ctx context.Context, cfg *config.Config, repo, target, branch string) error {
	common := s.checkoutOf(ctx, cfg, repo).common
	if fsx.Exists(target) {
		// Verify target is a linked worktree belonging to this repository's common git dir.
		if at := s.checkoutOf(ctx, cfg, target); at.linked() && at.top == fsx.Resolved(target) && common != "" && at.common == common {
			return nil
		}
	}
	// Check for branch ref collisions and headless repos before creating directories or worktrees.
	fresh := !s.hasBranch(ctx, cfg, repo, branch)
	if fresh {
		if err := s.beside(ctx, cfg, repo, target, branch); err != nil {
			return err
		}
		if s.headless(ctx, cfg, repo) {
			return fmt.Errorf("Cannot create worktree %s: repository %s does not have any commits yet for branch %s. Create an initial commit "+
				"first.", target, repo, branch)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o777); err != nil {
		why := err.Error()
		if failure, ok := errors.AsType[*os.PathError](err); ok {
			why = failure.Err.Error()
		}
		return fmt.Errorf("Cannot create worktree %s because parent directory %s could not be created: %s Move the blocking file or directory.",
			target, filepath.Dir(target), strs.Sentence(why))
	}
	// Keep <repo>/.worktrees ignored in .gitignore.
	if filepath.Dir(target) == filepath.Join(repo, ".worktrees") {
		ignoreWorktrees(repo)
	}
	existed := fsx.Lexists(target)
	args := []string{"worktree", "add", target, branch}
	if fresh {
		args = []string{"worktree", "add", "-b", branch, target, "HEAD"}
	}
	if ran, err := s.repoGit(ctx, cfg, repo, time.Minute, args...); err != nil {
		s.unmade(ctx, cfg, repo, target, branch, existed, fresh)
		return fmt.Errorf("Failed to create worktree %s on branch %s: %s", target, branch,
			strs.Sentence(strs.Line(cmp.Or(ran.Err, ran.Out, err.Error()))))
	}
	if s.boards.trees != nil {
		s.boards.trees.Hooks().Recorded(ctx, repo)
	}
	return nil
}

// unmade cleans up partially created worktree directories and fresh branches after a failed creation.
func (s *Store) unmade(ctx context.Context, cfg *config.Config, repo, target, branch string, existed, fresh bool) {
	if !existed {
		s.repoGit(ctx, cfg, repo, time.Minute, "worktree", "remove", "--force", target)
		if fsx.Lexists(target) {
			if err := os.RemoveAll(target); err != nil {
				log.Debug().Str("workspace", target).Err(err).Msg("Failed to remove leftover directory from failed worktree")
			}
		}
	}
	if fresh {
		s.repoGit(ctx, cfg, repo, 30*time.Second, "branch", "-d", branch)
	}
}

// runGit executes git non-interactively with hooks and fsmonitor disabled.
func (s *Store) runGit(ctx context.Context, cfg *config.Config, dir string, limit time.Duration, env map[string]string,
	args ...string) (runner.Ran, error) {
	host := s.boards.Host()
	if host == nil {
		return runner.Ran{Code: -1}, errors.New("Command execution is disabled on this server, so git did not run.")
	}
	// The macOS developer tools placeholder at /usr/bin/git opens an install dialog and fails, so it is refused before it is launched.
	if !git.UsableCommand("git", nil, dir) {
		return runner.Ran{Code: -1}, git.ErrStub
	}
	quiet := map[string]string{"GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "Never", "GIT_PAGER": "cat", "PAGER": "cat",
		"GIT_EDITOR": "true"}
	maps.Copy(quiet, env)
	argv := append([]string{"git", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)
	return host.Exec(ctx, cfg, runner.Process{Argv: argv, Name: "git", Dir: dir, Env: quiet, Limit: limit, Purpose: "kanban"})
}

// repoGit runs mutating git commands with sanitized repository environment and filter drivers disabled.
func (s *Store) repoGit(ctx context.Context, cfg *config.Config, repo string, limit time.Duration, args ...string) (runner.Ran, error) {
	env := git.RepoEnv(ctx, nil, repo)
	if env == nil {
		return runner.Ran{Code: -1}, errors.New("Repository filter settings could not be verified safely, so git did not run.")
	}
	settings := map[string]string{}
	for name, value := range env {
		if strings.HasPrefix(name, "GIT_CONFIG") {
			settings[name] = value
		}
	}
	return s.runGit(ctx, cfg, repo, limit, settings, args...)
}

// gitOut runs git and returns trimmed stdout, or empty on failure.
func (s *Store) gitOut(ctx context.Context, cfg *config.Config, dir string, args ...string) string {
	ran, err := s.runGit(ctx, cfg, dir, 30*time.Second, nil, args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(ran.Out)
}

// checkout describes resolved git paths for a directory.
type checkout struct {
	top, own, common string
}

// linked reports whether checkout is a linked worktree rather than the main repository.
func (c checkout) linked() bool {
	return c.own != "" && c.common != "" && c.own != c.common
}

// checkoutOf resolves git toplevel, git-dir, and common-dir for dir.
func (s *Store) checkoutOf(ctx context.Context, cfg *config.Config, dir string) checkout {
	lines := strings.Split(s.gitOut(ctx, cfg, dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir",
		"--git-common-dir"), "\n")
	if len(lines) != 3 {
		return checkout{}
	}
	resolved := func(line string) string {
		return fsx.Resolved(filepath.Clean(filepath.FromSlash(strings.TrimSpace(line))))
	}
	return checkout{top: resolved(lines[0]), own: resolved(lines[1]), common: resolved(lines[2])}
}

// branchOf returns the checked-out branch name for dir, or empty if detached or outside git.
func (s *Store) branchOf(ctx context.Context, cfg *config.Config, dir string) string {
	return s.gitOut(ctx, cfg, dir, "branch", "--show-current")
}

// hasBranch reports whether local branch exists in repo.
func (s *Store) hasBranch(ctx context.Context, cfg *config.Config, repo, branch string) bool {
	_, err := s.runGit(ctx, cfg, repo, 30*time.Second, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// headless reports whether repo has zero commits.
func (s *Store) headless(ctx context.Context, cfg *config.Config, repo string) bool {
	ran, err := s.runGit(ctx, cfg, repo, 30*time.Second, nil, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	return err != nil && ran.Code == 1
}

// beside checks whether creating branch would collide with an existing branch prefix or nested branch.
func (s *Store) beside(ctx context.Context, cfg *config.Config, repo, target, branch string) error {
	parts := strings.Split(branch, "/")
	for i := 1; i < len(parts); i++ {
		if prefix := strings.Join(parts[:i], "/"); s.hasBranch(ctx, cfg, repo, prefix) {
			return fmt.Errorf("Cannot create worktree %s: repository %s already has branch %s, blocking nested branch %s. "+
				"Rename %s or use /kanban create --branch <branch>.", target, repo, prefix, branch, prefix)
		}
	}
	inside := strings.TrimPrefix(s.gitOut(ctx, cfg, repo, "for-each-ref", "--count=1", "--format=%(refname)", "refs/heads/"+branch),
		"refs/heads/")
	if inside != "" {
		return fmt.Errorf("Cannot create worktree %s: repository %s already has nested branch %s under %s. "+
			"Rename %s or use /kanban create --branch <branch>.", target, repo, inside, branch, inside)
	}
	return nil
}

// repoAbove walks up from path to find the enclosing git repository root.
func (s *Store) repoAbove(ctx context.Context, cfg *config.Config, path string) string {
	current := fsx.Resolved(nearestExisting(path))
	for {
		if root := s.checkoutOf(ctx, cfg, current).top; root != "" {
			return root
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

// nearestExisting returns path or its nearest existing ancestor directory.
func nearestExisting(path string) string {
	current := filepath.Clean(path)
	for !fsx.Exists(current) {
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return current
}

// ignoreWorktrees appends .worktrees/ to repo/.gitignore if absent.
func ignoreWorktrees(repo string) {
	path := filepath.Join(repo, ".gitignore")
	existing := ""
	if data, err := os.ReadFile(path); err == nil {
		existing = strings.ToValidUTF8(strings.TrimPrefix(string(data), "\xef\xbb\xbf"), "�")
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Debug().Err(err).Msg("Could not update .gitignore")
		return
	}
	for line := range strings.Lines(existing) {
		if strings.TrimRight(line, "\r\n") == ".worktrees/" {
			return
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Debug().Err(err).Msg("Could not update .gitignore")
		return
	}
	defer f.Close()
	text := ".worktrees/\n"
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		text = "\n" + text
	}
	if _, err := f.WriteString(text); err != nil {
		log.Debug().Err(err).Msg("Could not update .gitignore")
	}
}

// tip logs and records the ephemeral scratch workspace warning once per machine.
func (s *Store) tip(ctx context.Context, id string) {
	mark, err := os.OpenFile(filepath.Join(s.boards.root(), "scratch-tip"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	mark.Close()
	log.Warn().Str("task", id).Msg("kanban: " + scratchTip)
	err = s.write(ctx, func(t *tx) error {
		return t.event(id, 0, EventScratchTip, map[string]any{"message": scratchTip})
	})
	if err != nil {
		log.Debug().Str("task", id).Err(err).Msg("Failed to record scratch workspace tip event on task")
	}
}

// cleanup removes a finished task's workspace when no active task or parent needs it.
func (s *Store) cleanup(ctx context.Context, id string) {
	task, err := s.Task(ctx, id)
	if err != nil {
		if !errors.Is(err, ErrNoTask) {
			log.Debug().Str("task", id).Err(err).Msg("Failed to inspect finished task workspace")
		}
		return
	}
	if !doneOrArchived(task.Status) {
		return
	}
	if path := s.removable(task); path != "" {
		if busy, err := s.busyChildren(ctx, id); err != nil || busy {
			log.Debug().Str("task", id).Str("kind", task.Workspace.Kind).Str("workspace", path).Err(err).
				Msg("Deferring workspace cleanup: unfinished children still need it")
		} else {
			s.sweep(ctx, task, path)
		}
	}
	// Re-check finished parent tasks that may no longer have active children.
	s.sweepParents(ctx, id)
}

// doneOrArchived reports whether status is Done or Archived.
func doneOrArchived(status string) bool {
	return status == Done || status == Archived
}

// removable returns the managed scratch or worktree path eligible for cleanup, or empty for user dir workspaces.
func (s *Store) removable(task Task) string {
	path := strings.TrimSpace(task.Workspace.Path)
	switch kind := cmp.Or(task.Workspace.Kind, Scratch); {
	case kind == Scratch && path == "":
		return filepath.Join(s.workspaces(), task.ID)
	case (kind == Scratch || kind == Worktree) && path != "":
		return filepath.Clean(fsx.ExpandHome(path))
	}
	return ""
}

// busyChildren reports whether task id has any non-done, non-archived child tasks.
func (s *Store) busyChildren(ctx context.Context, id string) (bool, error) {
	var busy bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT 1 FROM task_links l JOIN tasks t ON t.id = l.child_id `+
			`WHERE l.parent_id = ? AND t.status NOT IN (?, ?) LIMIT 1`, id, Done, Archived)
		if err != nil {
			return err
		}
		defer rows.Close()
		busy = rows.Next()
		return rows.Err()
	})
	return busy, err
}

// sweep deletes a managed scratch workspace or clean worktree if not shared or in use.
func (s *Store) sweep(ctx context.Context, task Task, path string) {
	if !fsx.IsDir(path) {
		return
	}
	if cmp.Or(task.Workspace.Kind, Scratch) == Worktree {
		cfg := s.settings(task.Assignee)
		at := s.checkoutOf(ctx, cfg, path)
		if !at.linked() || s.deferred(ctx, task.ID, path) {
			return
		}
		s.removeTree(ctx, cfg, task, path, at)
		return
	}
	if !s.managed(path) {
		log.Warn().Str("task", task.ID).Str("workspace", path).
			Msg("Preserving unmanaged scratch workspace outside board workspaces directory")
		return
	}
	if s.deferred(ctx, task.ID, path) {
		return
	}
	s.releaseTree(path)
	if err := os.RemoveAll(path); err != nil {
		log.Debug().Str("task", task.ID).Str("workspace", path).Err(err).Msg("Failed to fully remove scratch workspace")
		return
	}
	log.Debug().Str("task", task.ID).Str("workspace", path).Msg("Removed scratch workspace")
}

// sweepParents cleans up workspaces of finished parent tasks once all children finish.
func (s *Store) sweepParents(ctx context.Context, id string) {
	parents, err := s.Parents(ctx, id)
	if err != nil {
		log.Debug().Str("task", id).Err(err).Msg("Failed to check parent tasks for workspace cleanup")
		return
	}
	for _, parent := range parents {
		path := s.removable(parent)
		if !doneOrArchived(parent.Status) || path == "" {
			continue
		}
		if busy, err := s.busyChildren(ctx, parent.ID); err != nil || busy {
			continue
		}
		s.sweep(ctx, parent, path)
	}
}

// removeTree removes a clean linked worktree (and auto-generated wt/ branch unless project-linked).
func (s *Store) removeTree(ctx context.Context, cfg *config.Config, task Task, path string, at checkout) {
	tree := fsx.Resolved(path)
	if filepath.Base(at.common) != ".git" || at.top != tree {
		return
	}
	repo := filepath.Dir(at.common)
	if tree == fsx.Resolved(repo) {
		return
	}
	// Keep project branches so local commits remain preserved after worktree removal.
	kept := task.Project != "" && strings.TrimSpace(task.Workspace.Branch) != "" &&
		s.branchOf(ctx, cfg, tree) == strings.TrimSpace(task.Workspace.Branch)
	if worktrees.Dirty(tree, repo, 10*time.Second) || !kept && worktrees.Unpushed(tree, 10*time.Second) {
		log.Info().Str("task", task.ID).Str("workspace", path).
			Msg("Preserving finished task worktree: it has unpushed changes or commits")
		return
	}
	if blocked := worktrees.Blocked(tree); blocked != nil {
		log.Info().Str("task", task.ID).Str("workspace", path).Msg("Preserving finished task worktree: " + blocked.Reason)
		return
	}
	// Never delete the directory containing the current working directory.
	if cwd, err := os.Getwd(); err == nil && fsx.Within(fsx.Resolved(cwd), tree) {
		log.Warn().Str("task", task.ID).Str("workspace", path).Msg("Preserving finished task worktree: instance is running inside it")
		return
	}
	s.releaseTree(tree)
	ran, err := s.repoGit(ctx, cfg, repo, time.Minute, "worktree", "remove", path)
	if err != nil {
		time.Sleep(100 * time.Millisecond)
		ran, err = s.repoGit(ctx, cfg, repo, time.Minute, "worktree", "remove", path)
	}
	if err != nil {
		log.Warn().Str("task", task.ID).Str("workspace", path).Str("error", cmp.Or(ran.Err, ran.Out, err.Error())).
			Msg("git worktree remove failed for finished task")
		return
	}
	log.Debug().Str("task", task.ID).Str("workspace", path).Msg("Removed worktree workspace")
	// The push check above judged the commit the worktree was on, which need not be on the task's branch, so the branch goes only when
	// another ref keeps every commit on it.
	if branch := cmp.Or(strings.TrimSpace(task.Workspace.Branch), "wt/"+task.ID); task.Project == "" && strings.HasPrefix(branch, "wt/") {
		if why := worktrees.DropBranch(ctx, repo, branch); why != "" {
			log.Debug().Str("task", task.ID).Str("branch", branch).Msg("Kept the branch of a removed worktree, because " + why)
		}
	}
}

// releaseTree releases any external hooks (e.g., language servers) holding path before removal.
func (s *Store) releaseTree(path string) {
	if s.boards.trees != nil {
		s.boards.trees.Hooks().Release(path)
	}
}

// deferred reports whether cleanup must be skipped because another unfinished task or hook uses path, recording an event if so.
func (s *Store) deferred(ctx context.Context, id, path string) bool {
	reason, why := s.sharedBy(ctx, id, path), ""
	if reason == "" && s.boards.trees != nil {
		if why = s.boards.trees.Hooks().Holds(ctx, path); why != "" {
			reason = "held"
		}
	}
	switch reason {
	case "":
		return false
	case "shared":
		log.Warn().Str("task", id).Str("workspace", path).Msg("Deferring workspace cleanup: another unfinished task still uses it")
	case "held":
		log.Warn().Str("task", id).Str("workspace", path).Msg("Deferring workspace cleanup: " + why)
	default:
		log.Warn().Str("task", id).Str("workspace", path).Msg("Deferring workspace cleanup: cannot tell whether another task still uses it")
	}
	payload := map[string]any{"path": path, "reason": reason}
	if why != "" {
		payload["why"] = why
	}
	if err := s.write(ctx, func(t *tx) error { return t.event(id, 0, EventCleanupShared, payload) }); err != nil {
		log.Debug().Str("task", id).Err(err).Msg("Failed to record deferred cleanup event on task")
	}
	return true
}

// sharedBy reports whether another active task on any board uses path or any of its subdirectories.
func (s *Store) sharedBy(ctx context.Context, id, path string) string {
	key := fsx.Resolved(path)
	uses := func(store *Store, skip string) (bool, error) {
		var used bool
		err := store.read(ctx, func(q sqlitex.Querier) error {
			used = false
			rows, err := q.QueryContext(ctx, `SELECT workspace_path FROM tasks WHERE id != ? AND workspace_path != '' `+
				`AND status NOT IN (?, ?)`, skip, Done, Archived)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var other string
				if err := rows.Scan(&other); err != nil {
					return err
				}
				if fsx.Within(fsx.Resolved(fsx.ExpandHome(other)), key) {
					used = true
					return nil
				}
			}
			return rows.Err()
		})
		return used, err
	}
	used, err := uses(s, id)
	if err != nil {
		log.Warn().Str("task", id).Err(err).Msg("Failed to query active task workspaces")
		return "unknown"
	}
	if used {
		return "shared"
	}
	boards, err := s.boards.List(false)
	if err != nil {
		log.Warn().Str("task", id).Err(err).Msg("Failed to list boards for workspace sharing check")
		return "unknown"
	}
	for _, board := range boards {
		if board.Slug == s.slug || !fsx.IsFile(filepath.Join(s.boards.Folder(board.Slug), "kanban.db")) {
			continue
		}
		other, err := s.boards.Open(board.Slug)
		if err == nil {
			used, err = uses(other, "")
		}
		if err != nil {
			log.Warn().Str("task", id).Str("board", board.Slug).Err(err).Msg("Failed to check another board for shared workspace")
			return "unknown"
		}
		if used {
			return "shared"
		}
	}
	return ""
}

// managed reports whether path (and its symlink-resolved target) lies under any local board's workspaces directory.
func (s *Store) managed(path string) bool {
	boards := filepath.Dir(s.folder)
	entries, err := os.ReadDir(boards)
	if err != nil {
		return false
	}
	resolved := fsx.Resolved(path)
	written, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		root := filepath.Join(boards, entry.Name(), "workspaces")
		if !fsx.IsDir(root) {
			continue
		}
		rootResolved := fsx.Resolved(root)
		if fsx.Below(resolved, rootResolved) && (fsx.Below(written, root) || fsx.Below(written, rootResolved)) {
			return true
		}
	}
	return false
}

// preserve copies declared scratch workspace artifacts into task attachments via os.Root.
func (s *Store) preserve(ctx context.Context, task Task, artifacts []string, by string) ([]Attachment, error) {
	if cmp.Or(task.Workspace.Kind, Scratch) != Scratch || strings.TrimSpace(task.Workspace.Path) == "" {
		return nil, nil
	}
	workspace := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(task.Workspace.Path)))
	if !s.managed(workspace) {
		return nil, nil
	}
	root := fsx.Resolved(workspace)
	// Open the workspace via os.Root so symlinks cannot escape outside the scratch directory.
	folder, err := os.OpenRoot(root)
	if err == nil {
		defer folder.Close()
	}
	var kept []Attachment
	undo := func() {
		for _, attachment := range kept {
			if _, err := s.Detach(ctx, attachment.ID); err != nil {
				log.Debug().Str("task", task.ID).Int64("attachment", attachment.ID).Err(err).
					Msg("Failed to remove temporary attachment after artifact rejection")
			}
		}
	}
	for _, artifact := range artifacts {
		if artifact = strings.TrimSpace(artifact); artifact == "" {
			continue
		}
		path := fsx.ExpandHome(artifact)
		// Resolve relative artifact paths against the task workspace.
		if !filepath.IsAbs(path) {
			path = filepath.Join(workspace, path)
		}
		resolved := fsx.Resolved(path)
		rel, err := filepath.Rel(root, resolved)
		if err != nil || !fsx.Within(resolved, root) {
			continue
		}
		attachment, err := s.keepArtifact(ctx, task.ID, folder, rel, artifact, by)
		if err != nil {
			undo()
			return nil, err
		}
		kept = append(kept, attachment)
	}
	return kept, nil
}

// keepArtifact validates and attaches a single regular file within AttachmentLimit from os.Root.
func (s *Store) keepArtifact(ctx context.Context, task string, folder *os.Root, rel, artifact, by string) (Attachment, error) {
	unavailable := &Refusal{Kind: RefusedArtifacts, Message: "declared scratch artifact is unavailable or not a regular file: " + artifact}
	failed := func(err error) error {
		return &Refusal{Kind: RefusedArtifacts, Message: fmt.Sprintf("could not preserve declared scratch artifact %s: %s", artifact,
			strings.TrimSuffix(err.Error(), "."))}
	}
	if folder == nil {
		return Attachment{}, unavailable
	}
	info, err := folder.Stat(rel)
	switch {
	case err != nil || !info.Mode().IsRegular():
		return Attachment{}, unavailable
	case info.Size() > AttachmentLimit:
		return Attachment{}, &Refusal{Kind: RefusedArtifacts, Message: fmt.Sprintf("declared scratch artifact exceeds the %d-byte limit: %s",
			AttachmentLimit, artifact)}
	}
	file, err := folder.Open(rel)
	if err != nil {
		return Attachment{}, failed(err)
	}
	defer file.Close()
	// Verify the opened file matches the stat'd file to prevent TOCTOU replacement.
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return Attachment{}, unavailable
	}
	reader := &artifactReader{reader: file}
	attachment, err := s.Attach(ctx, task, filepath.Base(rel), "", reader, by)
	switch {
	case reader.over:
		if err == nil {
			if _, err := s.Detach(ctx, attachment.ID); err != nil {
				log.Debug().Str("task", task).Int64("attachment", attachment.ID).Err(err).
					Msg("Failed to remove oversized attachment")
			}
		}
		return Attachment{}, &Refusal{Kind: RefusedArtifacts, Message: fmt.Sprintf("declared scratch artifact grew beyond the size limit: %s",
			artifact)}
	case err != nil:
		return Attachment{}, failed(err)
	}
	return attachment, nil
}

// artifactReader aborts reading once total bytes exceed AttachmentLimit.
type artifactReader struct {
	reader io.Reader
	read   int64
	// True once bytes read exceed AttachmentLimit.
	over bool
}

func (r *artifactReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if r.read += int64(n); r.read > AttachmentLimit {
		r.over = true
		return n, errors.New("Artifact exceeded the attachment size limit.")
	}
	return n, err
}
