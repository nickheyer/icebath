package board

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the id of a project looks like, by which a filter names the tasks of a project gone from this computer
var projectForm = regexp.MustCompile(`^p_[0-9a-f]{8}$`)

// Projects tasks and boards are linked to
func (b *Boards) Projects() *projects.Projects {
	return b.projects
}

// Project not archived the text names by its id, slug or name: an error the user reads when none does
func (b *Boards) Project(text string) (projects.Project, error) {
	if b.projects == nil {
		return projects.Project{}, errors.New("This icebath has no project support, so tasks can't be linked to a project. Leave the project out.")
	}
	place, err := b.projects.Get(text)
	if unknown, ok := errors.AsType[*projects.Unknown](err); ok {
		return projects.Project{}, errors.New(unknown.Error() + " Leave the project out, or make it first with /projects create.")
	}
	if err != nil {
		return projects.Project{}, err
	}
	if place.Archived {
		return projects.Project{}, fmt.Errorf("The project %s is archived. Restore it with /projects restore %s, or leave the project out.",
			place.Title(), place.Slug)
	}
	return place, nil
}

// Title of the project of the id as a user reads it, the id itself when the project is gone. Empty for none
func (b *Boards) ProjectName(id string) string {
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	if place, ok, err := b.placed(id); err == nil && ok {
		return place.Title()
	}
	return id
}

// Id of the project a filter of tasks names by its id, slug or name, archived ones too, or the id of one gone from this computer as it was
// typed: an error the user reads when the text names none
func (b *Boards) ProjectID(text string) (string, error) {
	text = strings.TrimSpace(text)
	// An id names its own project alone, archived or gone, in any case, and never one whose name reads like it
	if id := strings.ToLower(text); projectForm.MatchString(id) {
		if place, ok, err := b.placed(id); err == nil && ok {
			return place.ID, nil
		}
		return id, nil
	}
	if b.projects == nil {
		return "", errors.New("This icebath has no project support, so tasks have no projects. Leave the project out.")
	}
	place, err := b.projects.Get(text)
	if unknown, ok := errors.AsType[*projects.Unknown](err); ok {
		return "", errors.New(unknown.Error() + " Leave the project out to list tasks for every project.")
	}
	if err != nil {
		return "", err
	}
	return place.ID, nil
}

// Project of the id a task or a board keeps, archived ones too, found by its id alone: false for one gone from this computer, an error when
// the projects can't be read
func (b *Boards) placed(id string) (projects.Project, bool, error) {
	if id = strings.TrimSpace(id); id == "" || b.projects == nil {
		return projects.Project{}, false, nil
	}
	kept, err := b.projects.Snapshot()
	if err != nil {
		return projects.Project{}, false, err
	}
	place, ok := kept.ByID(id)
	return place, ok, nil
}

// The projects as one read of them found them, which names the projects of every task and board of a list and offers those a board or a
// task can be linked to, so a list reads the projects once. For the one request that made it
type Names struct {
	// This icebath keeps projects, and they read as kept, or why they could not be read
	keeps bool
	kept  projects.Snapshot
	err   error
	// Title of each id named so far
	titles map[string]string
}

// The projects as they stand now, read once for all the tasks and boards a request shows
func (b *Boards) Names() *Names {
	names := &Names{keeps: b.projects != nil, titles: map[string]string{}}
	if names.keeps {
		names.kept, names.err = b.projects.Snapshot()
	}
	return names
}

// Title of the project of the id as ProjectName gives it: as a user reads it, the id itself when the project is gone or the projects can't
// be read. Empty for none
func (n *Names) Title(id string) string {
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	if title, ok := n.titles[id]; ok {
		return title
	}
	title := id
	if place, ok := n.kept.ByID(id); ok && n.err == nil {
		title = place.Title()
	}
	n.titles[id] = title
	return title
}

// Projects not archived, oldest first, each a copy of its own. false where this icebath keeps no projects, and why they can't be read
func (n *Names) Open() ([]projects.Project, bool, error) {
	switch {
	case !n.keeps:
		return nil, false, nil
	case n.err != nil:
		return nil, true, n.err
	}
	return n.kept.List(false), true, nil
}

// Takes the board back from the project it was just written bound to when that project, read again after the write, is archived or gone:
// asked, as one archived or deleted by another window or icebath between its check and the write is, the board is written again bound to
// the project it was bound to before, while that one is not archived either, otherwise to none, and the refusal is answered. Brought back
// from its archive bound to a project archived or gone since, it is written again bound to none and nothing is refused. Only while
// board.json still names that project, so a binding another window made since stays. A project archived before this read is let go of here,
// and one archived after it is archived after the write, so its archiving finds the board bound to it and unbinds it. Called holding the
// lock of the boards
func (b *Boards) unbound(board *Board, was string, asked bool) error {
	if board.Project == "" {
		return nil
	}
	place, ok, err := b.placed(board.Project)
	var refused error
	switch {
	case err == nil && ok && !place.Archived:
		return nil
	case err != nil && !asked:
		// Whether the project is there can't be told, so the binding the board came back with stays
		return nil
	case err != nil:
		refused = err
	case !ok:
		refused = fmt.Errorf("The project %s no longer exists. It was deleted while the board %s was bound to it. /projects list shows the "+
			"current projects.", board.Project, board.Slug)
	default:
		refused = fmt.Errorf("The project %s is archived. Restore it with /projects restore %s, or leave the project out.", place.Title(),
			place.Slug)
	}
	// Asked, the board goes back to the project it was bound to before while that one is still there and not archived, otherwise to none
	back := ""
	if asked && was != "" && !strings.EqualFold(was, board.Project) {
		if before, ok, err := b.placed(was); err == nil && ok && !before.Archived {
			back = was
		}
	}
	if now, ok := b.meta(board.Slug); ok && now.Project == board.Project {
		now.Project = back
		if err := b.save(&now); err != nil {
			stuck := fmt.Sprintf("The board %s is still bound to %s, as its board.json could not be written again: %s Bind it to another "+
				"with /kanban boards project %s <project>, or to none with /kanban boards project %s none.", board.Slug,
				b.ProjectName(board.Project), strs.Sentence(err.Error()), board.Slug, board.Slug)
			if !asked {
				return errors.New(stuck)
			}
			return errors.New(strs.Full(refused.Error()) + " " + stuck)
		}
	}
	board.Project = back
	if !asked {
		return nil
	}
	return refused
}

// Binds the board of the slug to no project while it is bound to the project of the id, as a project archived or deleted lets go of its
// boards, a board bound to another since, archived or gone left as it is: whether it was let go of
func (b *Boards) Unbind(slug, project string) (bool, error) {
	slug, err := Slug(slug)
	if err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	board, ok := b.meta(slug)
	if project = strings.TrimSpace(project); !ok || board.Archived || board.Project == "" || !strings.EqualFold(board.Project, project) {
		return false, nil
	}
	board.Project = ""
	if err := b.save(&board); err != nil {
		return false, err
	}
	return true, nil
}

// Whether the text given for a project names none: none in any case, or -, which no slug of a project can be. Any other word, null among
// them, may be the slug or the name of one
func NoProject(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "none", "-":
		return true
	}
	return false
}

// Id of the project a board is bound to as typed: none for nothing, none or -, otherwise the project not archived the text names by its id,
// slug or name
func (b *Boards) projectOf(text string) (string, error) {
	if text = strings.TrimSpace(text); text == "" || NoProject(text) {
		return "", nil
	}
	place, err := b.Project(text)
	if err != nil {
		return "", err
	}
	return place.ID, nil
}

// The spec linked to its project before its task is made: none when it is unlinked, otherwise the project it names, the one of the task of
// the worker that makes it, or the one the board is bound to. A task of a project works, unless it names another kind, in a worktree of the
// repository of the project's main folder, otherwise in the main folder itself. A worktree with no path of its own is put under .worktrees
// of that repository and a worktree with no branch of its own is on a branch of the project, both named once the task's id is drawn
func (s *Store) projectFor(ctx context.Context, spec Spec) (Spec, error) {
	if spec.Unlinked {
		spec.Project = ""
		return spec, nil
	}
	var place projects.Project
	switch {
	case strings.TrimSpace(spec.Project) != "":
		named, err := s.boards.Project(spec.Project)
		if err != nil {
			return Spec{}, err
		}
		place = named
	case strings.TrimSpace(spec.Creator) != "":
		creator, err := s.Task(ctx, spec.Creator)
		if err != nil && !errors.Is(err, ErrNoTask) {
			return Spec{}, err
		}
		if creator.Project != "" {
			own, ok, err := s.boards.placed(creator.Project)
			if err != nil {
				return Spec{}, err
			}
			if ok && !own.Archived {
				place = own
			}
		}
	}
	if place.ID == "" {
		bound, err := s.boards.Board(s.slug)
		if err != nil {
			return Spec{}, err
		}
		if bound.Project != "" {
			own, ok, err := s.boards.placed(bound.Project)
			switch {
			case err != nil:
				return Spec{}, err
			case !ok:
				return Spec{}, fmt.Errorf("The board %s is bound to the project %s, which is no longer on this computer. Bind the board to "+
					"another with /kanban boards project %s <project>, or create the task with the project set to none.", s.slug, bound.Project,
					s.slug)
			case own.Archived:
				return Spec{}, fmt.Errorf("The board %s is bound to the archived project %s. Restore it with /projects restore %s, bind the "+
					"board to another with /kanban boards project %s <project>, or create the task with the project set to none.", s.slug,
					own.Title(), own.Slug, s.slug)
			}
			place = own
		}
	}
	if place.ID == "" {
		return spec, nil
	}
	spec.Project = place.ID
	kind, path, main := strings.TrimSpace(spec.Workspace.Kind), strings.TrimSpace(spec.Workspace.Path), place.Main()
	// The main folder is needed where the kind is told by its repository, and where the task works in it or in a worktree of it
	if (kind == "" || path == "" && (kind == Dir || kind == Worktree)) && !fsx.IsDir(main) {
		return Spec{}, mainGone(place)
	}
	cfg := s.settings(spec.Assignee)
	repo := ""
	if kind == "" || kind == Worktree && path == "" {
		repo = s.repoOf(ctx, cfg, main)
	}
	if kind == "" {
		kind = Dir
		if repo != "" {
			kind = Worktree
		}
	}
	spec.Workspace.Kind = kind
	switch {
	case kind == Worktree && path == "" && repo == "":
		return Spec{}, fmt.Errorf("The main folder %s for the project %s is not in a git repository, so its tasks can't use a "+
			"worktree. Make it a dir task, or give the worktree's path.", fsx.Tilde(main), place.Title())
	case kind == Worktree && path == "":
		if err := s.rooted(ctx, cfg, repo, place); err != nil {
			return Spec{}, err
		}
		spec.repo = repo
	case kind == Dir && path == "":
		spec.Workspace.Path = main
	}
	if kind == Worktree && strings.TrimSpace(spec.Workspace.Branch) == "" {
		// git makes no branch inside the name of another, so a branch named the slug leaves the project's tasks no branch of their own
		if spec.repo != "" && s.hasBranch(ctx, cfg, spec.repo, place.Slug) {
			return Spec{}, fmt.Errorf("The repository %s has a branch %s, so git can't create task branches for the project %s, "+
				"which start with %s/. Rename that branch, or create the task with /kanban create --branch <another branch>.", fsx.Tilde(repo),
				place.Slug, place.Title(), place.Slug)
		}
		spec.slug = place.Slug
	}
	return spec, nil
}

// Refusal of a task of the project, whose main folder is gone from this computer or is no folder any longer
func mainGone(place projects.Project) error {
	main := place.Main()
	if fsx.Exists(main) {
		return fmt.Errorf("The main folder %s for the project %s is no longer a folder. Set another with /projects main %s <folder>, then "+
			"create the task.", fsx.Tilde(main), place.Title(), place.Slug)
	}
	return fmt.Errorf("The main folder %s for the project %s is gone from this computer. Set another with /projects main %s <folder>, then "+
		"create the task.", fsx.Tilde(main), place.Title(), place.Slug)
}

// Why no worktree of a task of the project can be made under .worktrees of the repository of its main folder: the repository has no commit
// yet for a tree to start from, or something that is no folder replaces .worktrees. nil when one can
func (s *Store) rooted(ctx context.Context, cfg *config.Config, repo string, place projects.Project) error {
	if s.headless(ctx, cfg, repo) {
		return fmt.Errorf("The repository %s for the project %s has no commits yet, and a task worktree needs a starting commit. Commit to it "+
			"first, or make it a dir task.", fsx.Tilde(repo), place.Title())
	}
	if trees := filepath.Join(repo, ".worktrees"); fsx.Exists(trees) && !fsx.IsDir(trees) {
		return fmt.Errorf("The repository %s for the project %s has a file %s in the task worktree location. Move it, or make it a dir task.",
			fsx.Tilde(repo), place.Title(), fsx.Tilde(trees))
	}
	return nil
}

// Project the tasks a split of the root makes take, the root's while it is not archived: its id, and for a root that works in a worktree
// the repository of the project's main folder each child's worktree is made under and the slug its branch starts with, empty while that
// repository can't be told or takes no tree of a task, the children's trees then made, or refused in words, as they start. The root's id
// alone while the projects can't be read. All empty for a root of no project, or one archived or gone, and an error when the root can't be
// read
func (s *Store) childProject(ctx context.Context, root string) (string, string, string, error) {
	task, err := s.Task(ctx, root)
	if errors.Is(err, ErrNoTask) || err == nil && task.Project == "" {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", err
	}
	place, ok, err := s.boards.placed(task.Project)
	switch {
	case err != nil:
		return task.Project, "", "", nil
	case !ok || place.Archived:
		return "", "", "", nil
	case task.Workspace.Kind != Worktree || !fsx.IsDir(place.Main()):
		return place.ID, "", "", nil
	}
	cfg := s.settings(task.Assignee)
	repo := s.repoOf(ctx, cfg, place.Main())
	if repo == "" || s.rooted(ctx, cfg, repo, place) != nil || s.hasBranch(ctx, cfg, repo, place.Slug) {
		return place.ID, "", "", nil
	}
	return place.ID, repo, place.Slug, nil
}

// Repository under whose .worktrees a task of a project that names no worktree path, such as a task of a split made while that repository
// could not be told, has its tree made as it starts, and the branch of the tree: the task's own, otherwise one of the project. Empty for a
// task of a project gone from this computer, whose tree is made where that of any task naming no path is. An error the user reads for a
// main folder gone, in no repository, or of a repository no tree can be made in
func (s *Store) projectTree(ctx context.Context, cfg *config.Config, task Task) (string, string, error) {
	place, ok, err := s.boards.placed(task.Project)
	if err != nil || !ok {
		return "", "", err
	}
	main := place.Main()
	if !fsx.IsDir(main) {
		return "", "", fmt.Errorf("The task %s uses a worktree in the project %s, but its main folder %s is gone from this computer or is no longer "+
			"a folder. Set another with /projects main %s <folder>.", task.ID, place.Title(), fsx.Tilde(main), place.Slug)
	}
	repo := s.repoOf(ctx, cfg, main)
	if repo == "" {
		return "", "", fmt.Errorf("The task %s uses a worktree in the project %s, but its main folder %s is not in a git repository. Set one "+
			"in a repository with /projects main %s <folder>, or make the task work in that folder with /kanban workspace %s dir.", task.ID,
			place.Title(), fsx.Tilde(main), place.Slug, task.ID)
	}
	if err := s.rooted(ctx, cfg, repo, place); err != nil {
		return "", "", err
	}
	return repo, cmp.Or(strings.TrimSpace(task.Workspace.Branch), projects.Branch(place.Slug, task.ID, task.Title)), nil
}

// Repository the worktrees of tasks of the folder are made under: the top of the checkout it lies in, or of the main checkout of a linked
// worktree, so no tree of a task is made inside another tree. Empty outside a repository
func (s *Store) repoOf(ctx context.Context, cfg *config.Config, folder string) string {
	at := s.checkoutOf(ctx, cfg, folder)
	if at.linked() && filepath.Base(at.common) == ".git" {
		return filepath.Dir(at.common)
	}
	return at.top
}
