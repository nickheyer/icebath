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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the board tells once on this computer, the first time a task works in a scratch folder
const scratchTip = "scratch workspaces are ephemeral — they're deleted when the task completes. Use /kanban create --workspace worktree " +
	"(git worktree) or --workspace dir:/abs/path (existing dir) to preserve worker output."

// Readies the workspace of a claimed task, a worktree made where it is one: the workspace, kept on the task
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
		err = fmt.Errorf("The task %s has the workspace kind %s, which is none of scratch, dir and worktree.", task.ID, kind)
	}
	if err != nil {
		return Workspace{}, err
	}
	// The workspace is kept for the run that was claimed alone, so a task taken back meanwhile is left as it is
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
			return moved(now, task.Run, "have its workspace readied")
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

// Folder of a scratch or dir task: a folder of its own under the board's scratch folder for a scratch task that names none, else the
// absolute path it names
func (s *Store) folderOf(task Task, kind string) (Workspace, error) {
	path := strings.TrimSpace(task.Workspace.Path)
	switch {
	case path == "" && kind == Scratch:
		return Workspace{Kind: Scratch, Path: filepath.Join(s.workspaces(), task.ID), Branch: task.Workspace.Branch}, nil
	case path == "":
		return Workspace{}, fmt.Errorf("The task %s works in a folder of this computer but names none. Point it at one with /kanban "+
			"workspace %s dir:<absolute path>.", task.ID, task.ID)
	}
	expanded := fsx.ExpandHome(path)
	if !filepath.IsAbs(expanded) {
		return Workspace{}, fmt.Errorf("The task %s names the folder %s, which is not an absolute path, so where it lies can't be told. "+
			"Point it at an absolute one with /kanban workspace %s %s:<absolute path>.", task.ID, path, task.ID, kind)
	}
	return Workspace{Kind: kind, Path: filepath.Clean(expanded), Branch: task.Workspace.Branch}, nil
}

// Worktree of a worktree task, made when it is not there yet: at the path the task names, or under .worktrees of the repository it names,
// of the main folder of its project or of the board's default repository; on the task's branch, else one of its project, else wt/<id>
func (s *Store) worktree(ctx context.Context, cfg *config.Config, task Task) (Workspace, error) {
	branch := cmp.Or(strings.TrimSpace(task.Workspace.Branch), "wt/"+task.ID)
	// git is handed the branch as a word of its own, which it would read as an option when it starts with a dash
	if strings.HasPrefix(branch, "-") {
		return Workspace{}, fmt.Errorf("The task %s names the branch %s, and a branch can't start with a dash. Give it another with "+
			"/kanban workspace %s worktree --branch <branch>.", task.ID, branch, task.ID)
	}
	path := strings.TrimSpace(task.Workspace.Path)
	if path == "" && task.Project != "" {
		// A task of a project made while the repository of its main folder could not be told, such as one of a split, has its tree there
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
			return Workspace{}, fmt.Errorf("The task %s works in a git worktree but names no repository, and the board %s has no default "+
				"repository. Set one with /kanban boards workdir %s <path of a git repository>, or point the task at one with /kanban "+
				"workspace %s worktree:<absolute path of a repository>.", task.ID, s.slug, s.slug, task.ID)
		}
		anchor := fsx.ExpandHome(workdir)
		if !filepath.IsAbs(anchor) {
			return Workspace{}, fmt.Errorf("The default repository %s of the board %s is not an absolute path. Set an absolute one with "+
				"/kanban boards workdir %s <path of a git repository>.", workdir, s.slug, s.slug)
		}
		repo := s.checkoutOf(ctx, cfg, anchor).top
		if repo == "" {
			return Workspace{}, fmt.Errorf("The task %s works in a git worktree, but the default repository %s of the board %s is not "+
				"inside a git repository. Set another with /kanban boards workdir %s <path of a git repository>.", task.ID, workdir, s.slug,
				s.slug)
		}
		return s.anchored(ctx, cfg, repo, task.ID, branch)
	}
	requested := filepath.Clean(fsx.ExpandHome(path))
	if !filepath.IsAbs(requested) {
		return Workspace{}, fmt.Errorf("The task %s names the worktree path %s, which is not an absolute path. Point it at an absolute "+
			"one with /kanban workspace %s worktree:<absolute path>.", task.ID, path, task.ID)
	}
	resolved := fsx.Resolved(requested)
	if fsx.Exists(requested) {
		at := s.checkoutOf(ctx, cfg, requested)
		if at.linked() {
			actual := s.branchOf(ctx, cfg, requested)
			if actual == branch {
				return Workspace{Kind: Worktree, Path: resolved, Branch: actual}, nil
			}
			// A tree of another branch at the path is someone else's: the task gets a tree of its own beside it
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
		// The top of a repository names the repository, the task's tree made under its .worktrees
		if at.top != "" && at.top == resolved {
			return s.anchored(ctx, cfg, at.top, task.ID, branch)
		}
	}
	repo := s.repoAbove(ctx, cfg, filepath.Dir(requested))
	if repo == "" {
		return Workspace{}, fmt.Errorf("The task %s names the worktree path %s, which is neither inside a git repository nor the top of "+
			"one. Point it at one with /kanban workspace %s worktree:<path of a git repository>.", task.ID, path, task.ID)
	}
	if err := s.ensureTree(ctx, cfg, repo, requested, branch); err != nil {
		return Workspace{}, err
	}
	return Workspace{Kind: Worktree, Path: requested, Branch: branch}, nil
}

// Tree of the task under .worktrees of the repository, made when it is not there yet
func (s *Store) anchored(ctx context.Context, cfg *config.Config, repo, id, branch string) (Workspace, error) {
	target := filepath.Join(repo, ".worktrees", id)
	if err := s.ensureTree(ctx, cfg, repo, target, branch); err != nil {
		return Workspace{}, err
	}
	return Workspace{Kind: Worktree, Path: target, Branch: branch}, nil
}

// Makes the target a linked worktree of the repository on the branch, from HEAD on a new branch or on the branch that is there already,
// what a failed try made swept again; nothing when the target is the top of a linked worktree of the repository already
func (s *Store) ensureTree(ctx context.Context, cfg *config.Config, repo, target, branch string) error {
	common := s.checkoutOf(ctx, cfg, repo).common
	if fsx.Exists(target) {
		// A folder of the main checkout, or of a tree inside it, is no tree of the task's own
		if at := s.checkoutOf(ctx, cfg, target); at.linked() && at.top == fsx.Resolved(target) && common != "" && at.common == common {
			return nil
		}
	}
	// A branch git can't make beside the branches of the repository, or from a repository with no commit, is refused before anything is
	// made for it
	fresh := !s.hasBranch(ctx, cfg, repo, branch)
	if fresh {
		if err := s.beside(ctx, cfg, repo, target, branch); err != nil {
			return err
		}
		if s.headless(ctx, cfg, repo) {
			return fmt.Errorf("The worktree %s could not be made: the repository %s has no commit yet for the branch %s to start from. Commit "+
				"to it first.", target, repo, branch)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o777); err != nil {
		why := err.Error()
		if failure, ok := errors.AsType[*os.PathError](err); ok {
			why = failure.Err.Error()
		}
		return fmt.Errorf("The worktree %s could not be made, as the folder %s can't be made there: %s Move what is in its way.", target,
			filepath.Dir(target), strs.Sentence(why))
	}
	// The tree folder of the repository is kept out of its own status, as the worktrees host keeps it for the trees it makes there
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
		return fmt.Errorf("The worktree %s could not be made on the branch %s: %s", target, branch,
			strs.Sentence(strs.Line(cmp.Or(ran.Err, ran.Out, err.Error()))))
	}
	if s.boards.trees != nil {
		s.boards.trees.Hooks().Recorded(ctx, repo)
	}
	return nil
}

// Sweeps what a failed try to make a tree left of its own: the folder and the record of the tree in the repository when nothing was at the
// target before, and the branch the try made, which git deletes only while it holds nothing that is not merged
func (s *Store) unmade(ctx context.Context, cfg *config.Config, repo, target, branch string, existed, fresh bool) {
	if !existed {
		s.repoGit(ctx, cfg, repo, time.Minute, "worktree", "remove", "--force", target)
		if fsx.Lexists(target) {
			if err := os.RemoveAll(target); err != nil {
				log.Debug().Str("workspace", target).Err(err).Msg("What a failed worktree add left was not wholly removed")
			}
		}
	}
	if fresh {
		s.repoGit(ctx, cfg, repo, 30*time.Second, "branch", "-d", branch)
	}
}

// Runs git in the folder through the runner host under the settings of the profile with the variables given over them, no hook and no file
// monitor run and nothing asked of anyone: what it wrote, and an error when it could not run or exited other than zero
func (s *Store) runGit(ctx context.Context, cfg *config.Config, dir string, limit time.Duration, env map[string]string,
	args ...string) (runner.Ran, error) {
	host := s.boards.Host()
	if host == nil {
		return runner.Ran{Code: -1}, errors.New("Nothing runs programs in this icebath, so git did not run.")
	}
	quiet := map[string]string{"GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "Never", "GIT_PAGER": "cat", "PAGER": "cat",
		"GIT_EDITOR": "true"}
	maps.Copy(quiet, env)
	argv := append([]string{"git", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)
	return host.Exec(ctx, cfg, runner.Process{Argv: argv, Name: "git", Dir: dir, Env: quiet, Limit: limit, Purpose: "kanban"})
}

// Runs git that changes the repository, with icebath's own settings of git in place of the user's and every filter driver the repository
// names turned off, so making or removing a tree runs no program its settings name: what it wrote, and an error when it could not run,
// exited other than zero, or those filter drivers can't be told with certainty
func (s *Store) repoGit(ctx context.Context, cfg *config.Config, repo string, limit time.Duration, args ...string) (runner.Ran, error) {
	env := git.RepoEnv(ctx, nil, repo)
	if env == nil {
		return runner.Ran{Code: -1}, errors.New("The filter settings of the repository could not be read with certainty, so git did not " +
			"change it.")
	}
	settings := map[string]string{}
	for name, value := range env {
		if strings.HasPrefix(name, "GIT_CONFIG") {
			settings[name] = value
		}
	}
	return s.runGit(ctx, cfg, repo, limit, settings, args...)
}

// Trimmed output of git in the folder when it succeeded, empty otherwise
func (s *Store) gitOut(ctx context.Context, cfg *config.Config, dir string, args ...string) string {
	ran, err := s.runGit(ctx, cfg, dir, 30*time.Second, nil, args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(ran.Out)
}

// Where a folder lies in git, each part with its links resolved: the top of its checkout, the git folder of that checkout and the folder
// of the objects of its repository; empty outside a checkout
type checkout struct {
	top, own, common string
}

// Whether the checkout is a linked worktree, its git folder apart from the folder of the objects of its repository
func (c checkout) linked() bool {
	return c.own != "" && c.common != "" && c.own != c.common
}

// Checkout the folder lies in, as git finds it from there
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

// Branch the checkout has out, empty when it is detached or outside a repository
func (s *Store) branchOf(ctx context.Context, cfg *config.Config, dir string) string {
	return s.gitOut(ctx, cfg, dir, "branch", "--show-current")
}

// Whether the repository has the local branch
func (s *Store) hasBranch(ctx context.Context, cfg *config.Config, repo, branch string) bool {
	_, err := s.runGit(ctx, cfg, repo, 30*time.Second, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// Whether the repository has no commit yet for a new branch to start from, as git tells it; false while git can't tell
func (s *Store) headless(ctx context.Context, cfg *config.Config, repo string) bool {
	ran, err := s.runGit(ctx, cfg, repo, 30*time.Second, nil, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	return err != nil && ran.Code == 1
}

// Refusal of a new branch git can't make beside the branches of the repository: a branch there is named by a leading part of it, such as
// payments beside payments/t_1a2b3c4d, or lies inside its name; nil when neither is so
func (s *Store) beside(ctx context.Context, cfg *config.Config, repo, target, branch string) error {
	parts := strings.Split(branch, "/")
	for i := 1; i < len(parts); i++ {
		if prefix := strings.Join(parts[:i], "/"); s.hasBranch(ctx, cfg, repo, prefix) {
			return fmt.Errorf("The worktree %s could not be made: the repository %s has a branch %s, so git can't make the branch %s inside "+
				"that name. Rename the branch %s, or make the task again with /kanban create --branch <another branch>.", target, repo, prefix,
				branch, prefix)
		}
	}
	inside := strings.TrimPrefix(s.gitOut(ctx, cfg, repo, "for-each-ref", "--count=1", "--format=%(refname)", "refs/heads/"+branch),
		"refs/heads/")
	if inside != "" {
		return fmt.Errorf("The worktree %s could not be made: the repository %s has a branch %s inside the name %s, so git can't make a "+
			"branch of that name. Rename the branch %s, or make the task again with /kanban create --branch <another branch>.", target, repo,
			inside, branch, inside)
	}
	return nil
}

// Top of the repository the nearest folder of the path that is there lies in, looking further up while one is not; empty when none is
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

// Nearest folder of the path that is there, the path itself when it is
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

// Adds .worktrees/ to the .gitignore of the repository when it is not there, a failure logged at debug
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

// Tells once on this computer, in the log and on the task, that a scratch workspace goes when its task is done; the icebath that makes
// the mark first tells it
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
		log.Debug().Str("task", id).Err(err).Msg("The scratch workspace tip was not kept on the task")
	}
}

// Removes the workspace of a done or archived task when nothing else needs it, after the commit
func (s *Store) cleanup(ctx context.Context, id string) {
	task, err := s.Task(ctx, id)
	if err != nil {
		if !errors.Is(err, ErrNoTask) {
			log.Debug().Str("task", id).Err(err).Msg("A finished task's workspace was not looked at")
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
	// The parents that waited on this task to finish are looked at whether its own workspace went or stays
	s.sweepParents(ctx, id)
}

// Whether the status is one no worker runs in again unless a person reopens the task
func doneOrArchived(status string) bool {
	return status == Done || status == Archived
}

// Folder the board removes once the task is done: its scratch folder, the one of its own under the board's scratch folder for a scratch
// task that keeps none, or its worktree; empty for a folder of this computer the task names, which is never removed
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

// Whether a child of the task is neither done nor archived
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

// Removes the workspace at the path of a finished task that no unfinished child needs: a worktree when it holds no work of its own and
// nothing else uses it, a scratch folder inside the scratch folder of a board when nothing else uses it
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
			Msg("A scratch workspace outside the scratch folder of every board was kept rather than removed")
		return
	}
	if s.deferred(ctx, task.ID, path) {
		return
	}
	s.releaseTree(path)
	if err := os.RemoveAll(path); err != nil {
		log.Debug().Str("task", task.ID).Str("workspace", path).Err(err).Msg("A scratch workspace was not wholly removed")
		return
	}
	log.Debug().Str("task", task.ID).Str("workspace", path).Msg("Removed scratch workspace")
}

// Removes the workspaces of the finished parents of the task that waited for their children to finish
func (s *Store) sweepParents(ctx context.Context, id string) {
	parents, err := s.Parents(ctx, id)
	if err != nil {
		log.Debug().Str("task", id).Err(err).Msg("The parents of a finished task were not looked at for their workspaces")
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

// Removes the linked worktree of a finished task when the workspace is the whole tree and it holds no change, no commit that is not pushed
// but those on the branch of a task of a project, which the board keeps, and nothing else no branch keeps, as the worktrees host removes a
// tree its session is done with, then its branch when the board named it for a task of no project; any doubt keeps the tree
func (s *Store) removeTree(ctx context.Context, cfg *config.Config, task Task, path string, at checkout) {
	tree := fsx.Resolved(path)
	if filepath.Base(at.common) != ".git" || at.top != tree {
		return
	}
	repo := filepath.Dir(at.common)
	if tree == fsx.Resolved(repo) {
		return
	}
	// The branch of a task of a project stays, so the commits of its tree, while the tree has that branch out, stay once the tree goes
	kept := task.Project != "" && strings.TrimSpace(task.Workspace.Branch) != "" &&
		s.branchOf(ctx, cfg, tree) == strings.TrimSpace(task.Workspace.Branch)
	if worktrees.Dirty(tree, repo, 10*time.Second) || !kept && worktrees.Unpushed(tree, 10*time.Second) {
		log.Info().Str("task", task.ID).Str("workspace", path).
			Msg("Preserving the worktree of a finished task: it holds changes or commits that are not pushed")
		return
	}
	if blocked := worktrees.Blocked(tree); blocked != nil {
		log.Info().Str("task", task.ID).Str("workspace", path).Msg("Preserving the worktree of a finished task: " + blocked.Reason)
		return
	}
	// icebath never changes its own folder, which every part of it shares: a tree it stands in stays
	if cwd, err := os.Getwd(); err == nil && fsx.Within(fsx.Resolved(cwd), tree) {
		log.Warn().Str("task", task.ID).Str("workspace", path).Msg("Preserving the worktree of a finished task: icebath runs inside it")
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
			Msg("git worktree remove failed for a finished task")
		return
	}
	log.Debug().Str("task", task.ID).Str("workspace", path).Msg("Removed worktree workspace")
	if branch := cmp.Or(strings.TrimSpace(task.Workspace.Branch), "wt/"+task.ID); task.Project == "" && strings.HasPrefix(branch, "wt/") {
		if ran, err := s.repoGit(ctx, cfg, repo, 30*time.Second, "branch", "-D", branch); err != nil {
			log.Debug().Str("task", task.ID).Str("branch", branch).Str("error", cmp.Or(ran.Err, err.Error())).
				Msg("The branch of a removed worktree was kept")
		}
	}
}

// Lets go of what features keep rooted in the folder, such as language servers, before it is removed
func (s *Store) releaseTree(path string) {
	if s.boards.trees != nil {
		s.boards.trees.Hooks().Release(path)
	}
}

// Whether the workspace of the task must stay for now because another unfinished task of a board of this computer works in it, it can't
// be told whether one does, or a feature still needs it; recorded on the task when so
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
		log.Debug().Str("task", id).Err(err).Msg("A deferred workspace cleanup was not recorded on the task")
	}
	return true
}

// Why another task may still work in the folder: shared when an unfinished task of this board or another works in it or in a folder inside
// it, unknown when a board can't be read; empty when none does. A board that has no file yet has no task and is not made for the look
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
		log.Warn().Str("task", id).Err(err).Msg("Cannot read the workspaces of the unfinished tasks of the board")
		return "unknown"
	}
	if used {
		return "shared"
	}
	boards, err := s.boards.List(false)
	if err != nil {
		log.Warn().Str("task", id).Err(err).Msg("Cannot list the boards to look for another task in a workspace")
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
			log.Warn().Str("task", id).Str("board", board.Slug).Err(err).Msg("Cannot read another board to look for a task in a workspace")
			return "unknown"
		}
		if used {
			return "shared"
		}
	}
	return ""
}

// Whether the path lies inside the scratch folder of a board of this computer, both with its links followed and as written, the scratch
// folder itself not counted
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

// Copies the declared artifacts inside the scratch workspace into attachments, refusing a missing or oversized one
func (s *Store) preserve(ctx context.Context, task Task, artifacts []string, by string) ([]Attachment, error) {
	if cmp.Or(task.Workspace.Kind, Scratch) != Scratch || strings.TrimSpace(task.Workspace.Path) == "" {
		return nil, nil
	}
	workspace := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(task.Workspace.Path)))
	if !s.managed(workspace) {
		return nil, nil
	}
	root := fsx.Resolved(workspace)
	// Every artifact is read through the workspace opened once, so no link put in the way while it is read leads outside it; a workspace
	// that is gone has none to read
	folder, err := os.OpenRoot(root)
	if err == nil {
		defer folder.Close()
	}
	var kept []Attachment
	undo := func() {
		for _, attachment := range kept {
			if _, err := s.Detach(ctx, attachment.ID); err != nil {
				log.Debug().Str("task", task.ID).Int64("attachment", attachment.ID).Err(err).
					Msg("A copy of an artifact was left after the artifacts were refused")
			}
		}
	}
	for _, artifact := range artifacts {
		if artifact = strings.TrimSpace(artifact); artifact == "" {
			continue
		}
		path := fsx.ExpandHome(artifact)
		// A worker works in its workspace, so a path it does not give whole is read there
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

// Keeps one artifact, at rel inside the workspace opened as folder, as an attachment of the task, read through the folder alone; refused
// when it is not a regular file there, is larger than an attachment holds, or grows past that while it is read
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
	// What is copied is the file looked at, never one put in its place since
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
					Msg("A copy of an artifact that grew past the limit was left")
			}
		}
		return Attachment{}, &Refusal{Kind: RefusedArtifacts, Message: fmt.Sprintf("declared scratch artifact grew beyond the size limit: %s",
			artifact)}
	case err != nil:
		return Attachment{}, failed(err)
	}
	return attachment, nil
}

// Reader of an artifact that stops once more than an attachment holds was read
type artifactReader struct {
	reader io.Reader
	read   int64
	// More than the limit was read
	over bool
}

func (r *artifactReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if r.read += int64(n); r.read > AttachmentLimit {
		r.over = true
		return n, errors.New("The artifact grew beyond the most an attachment holds.")
	}
	return n, err
}
