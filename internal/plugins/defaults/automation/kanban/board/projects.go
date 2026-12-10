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

// Pattern matching canonical project IDs (p_ followed by 8 hex digits).
var projectForm = regexp.MustCompile(`^p_[0-9a-f]{8}$`)

// Projects returns the shared project registry.
func (b *Boards) Projects() *projects.Projects {
	return b.projects
}

// Project resolves an active (non-archived) project by ID, slug, or name.
func (b *Boards) Project(text string) (projects.Project, error) {
	if b.projects == nil {
		return projects.Project{}, errors.New("Projects are not enabled in this instance; omit the project field.")
	}
	place, err := b.projects.Get(text)
	if unknown, ok := errors.AsType[*projects.Unknown](err); ok {
		return projects.Project{}, errors.New(unknown.Error() + " Omit the project or create it with /projects create.")
	}
	if err != nil {
		return projects.Project{}, err
	}
	if place.Archived {
		return projects.Project{}, fmt.Errorf("Project %s is archived. Restore it with /projects restore %s or omit the project.",
			place.Title(), place.Slug)
	}
	return place, nil
}

// ProjectName returns the display title for project id, falling back to id if missing or empty if unset.
func (b *Boards) ProjectName(id string) string {
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	if place, ok, err := b.placed(id); err == nil && ok {
		return place.Title()
	}
	return id
}

// ProjectID resolves a project filter (including archived or deleted IDs) to its canonical ID.
func (b *Boards) ProjectID(text string) (string, error) {
	text = strings.TrimSpace(text)
	// Match canonical project IDs directly, even if archived or deleted.
	if id := strings.ToLower(text); projectForm.MatchString(id) {
		if place, ok, err := b.placed(id); err == nil && ok {
			return place.ID, nil
		}
		return id, nil
	}
	if b.projects == nil {
		return "", errors.New("Projects are not enabled in this instance; omit the project filter.")
	}
	place, err := b.projects.Get(text)
	if unknown, ok := errors.AsType[*projects.Unknown](err); ok {
		return "", errors.New(unknown.Error() + " Omit the project filter to list tasks across all projects.")
	}
	if err != nil {
		return "", err
	}
	return place.ID, nil
}

// placed looks up a project (including archived) by ID in the snapshot.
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

// Names caches a single project snapshot for formatting task and board lists in one request.
type Names struct {
	// Whether project support is enabled, the cached snapshot, and any load error.
	keeps bool
	kept  projects.Snapshot
	err   error
	// Memoized project titles keyed by ID.
	titles map[string]string
}

// Names snapshots current projects for lookups during a single request.
func (b *Boards) Names() *Names {
	names := &Names{keeps: b.projects != nil, titles: map[string]string{}}
	if names.keeps {
		names.kept, names.err = b.projects.Snapshot()
	}
	return names
}

// Title returns the cached display title for project id, falling back to id if unavailable.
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

// Open returns active projects oldest first, whether projects are enabled, and any snapshot error.
func (n *Names) Open() ([]projects.Project, bool, error) {
	switch {
	case !n.keeps:
		return nil, false, nil
	case n.err != nil:
		return nil, true, n.err
	}
	return n.kept.List(false), true, nil
}

// unbound reverts or clears board.Project if a post-save check shows the project was concurrently archived or deleted; caller must hold b.mu.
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
		// Preserve restored board binding if project snapshot failed to load.
		return nil
	case err != nil:
		refused = err
	case !ok:
		refused = fmt.Errorf("Project %s no longer exists (deleted while binding board %s). Run /projects list to view active projects.",
			board.Project, board.Slug)
	default:
		refused = fmt.Errorf("Project %s is archived. Restore it with /projects restore %s or omit the project.", place.Title(),
			place.Slug)
	}
	// Restore prior active project if requested, otherwise clear the binding.
	back := ""
	if asked && was != "" && !strings.EqualFold(was, board.Project) {
		if before, ok, err := b.placed(was); err == nil && ok && !before.Archived {
			back = was
		}
	}
	if now, ok := b.meta(board.Slug); ok && now.Project == board.Project {
		now.Project = back
		if err := b.save(&now); err != nil {
			stuck := fmt.Sprintf("Board %s remains bound to %s because board.json could not be updated: %s Rebind with "+
				"/kanban boards project %s <project> or clear with /kanban boards project %s none.", board.Slug,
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

// Unbind clears board slug's project binding if it currently matches project, returning whether it changed.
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

// NoProject reports whether text explicitly clears a project binding ("none" or "-").
func NoProject(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "none", "-":
		return true
	}
	return false
}

// projectOf resolves a board project flag to a project ID, or empty if cleared.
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

// projectFor resolves task project inheritance (spec -> creator -> board) and configures worktree/dir defaults.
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
				return Spec{}, fmt.Errorf("Board %s is bound to missing project %s. Rebind with /kanban boards project %s <project> or "+
					"create the task with project=none.", s.slug, bound.Project, s.slug)
			case own.Archived:
				return Spec{}, fmt.Errorf("Board %s is bound to archived project %s. Restore it with /projects restore %s, rebind with "+
					"/kanban boards project %s <project>, or create the task with project=none.", s.slug, own.Title(), own.Slug, s.slug)
			}
			place = own
		}
	}
	if place.ID == "" {
		return spec, nil
	}
	spec.Project = place.ID
	kind, path, main := strings.TrimSpace(spec.Workspace.Kind), strings.TrimSpace(spec.Workspace.Path), place.Main()
	// Validate the project's main directory when deriving workspace kind or default paths.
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
		return Spec{}, fmt.Errorf("Project %s main directory %s is not a git repository, so tasks cannot use a worktree. "+
			"Use a dir workspace or specify a worktree path.", place.Title(), fsx.Tilde(main))
	case kind == Worktree && path == "":
		if err := s.rooted(ctx, cfg, repo, place); err != nil {
			return Spec{}, err
		}
		spec.repo = repo
	case kind == Dir && path == "":
		spec.Workspace.Path = main
	}
	if kind == Worktree && strings.TrimSpace(spec.Workspace.Branch) == "" {
		// Git cannot create <slug>/<task> branches if a branch named <slug> already exists.
		if spec.repo != "" && s.hasBranch(ctx, cfg, spec.repo, place.Slug) {
			return Spec{}, fmt.Errorf("Repository %s already has a branch named %s, blocking project %s task branches under %s/. "+
				"Rename that branch or pass /kanban create --branch <branch>.", fsx.Tilde(repo), place.Slug, place.Title(), place.Slug)
		}
		spec.slug = place.Slug
	}
	return spec, nil
}

// mainGone returns an error when a project's main path is missing or not a directory.
func mainGone(place projects.Project) error {
	main := place.Main()
	if fsx.Exists(main) {
		return fmt.Errorf("Main path %s for project %s is not a directory. Update it with /projects main %s <folder> before creating "+
			"the task.", fsx.Tilde(main), place.Title(), place.Slug)
	}
	return fmt.Errorf("Main directory %s for project %s does not exist. Update it with /projects main %s <folder> before creating "+
		"the task.", fsx.Tilde(main), place.Title(), place.Slug)
}

// rooted checks that repo has at least one commit and no non-directory file blocking .worktrees.
func (s *Store) rooted(ctx context.Context, cfg *config.Config, repo string, place projects.Project) error {
	if s.headless(ctx, cfg, repo) {
		return fmt.Errorf("Repository %s for project %s has no commits yet; create an initial commit or use a dir workspace.",
			fsx.Tilde(repo), place.Title())
	}
	if trees := filepath.Join(repo, ".worktrees"); fsx.Exists(trees) && !fsx.IsDir(trees) {
		return fmt.Errorf("Repository %s for project %s has a file blocking %s. Move that file or use a dir workspace.",
			fsx.Tilde(repo), place.Title(), fsx.Tilde(trees))
	}
	return nil
}

// childProject resolves inherited project ID, git repo path, and project slug for decomposed subtasks.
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

// projectTree resolves the repository and branch for a project-linked worktree task at execution time.
func (s *Store) projectTree(ctx context.Context, cfg *config.Config, task Task) (string, string, error) {
	place, ok, err := s.boards.placed(task.Project)
	if err != nil || !ok {
		return "", "", err
	}
	main := place.Main()
	if !fsx.IsDir(main) {
		return "", "", fmt.Errorf("Task %s requires a worktree in project %s, but main directory %s is missing. Update it with "+
			"/projects main %s <folder>.", task.ID, place.Title(), fsx.Tilde(main), place.Slug)
	}
	repo := s.repoOf(ctx, cfg, main)
	if repo == "" {
		return "", "", fmt.Errorf("Task %s requires a worktree in project %s, but %s is not a git repository. Update it with "+
			"/projects main %s <folder> or switch to /kanban workspace %s dir.", task.ID, place.Title(), fsx.Tilde(main), place.Slug,
			task.ID)
	}
	if err := s.rooted(ctx, cfg, repo, place); err != nil {
		return "", "", err
	}
	return repo, cmp.Or(strings.TrimSpace(task.Workspace.Branch), projects.Branch(place.Slug, task.ID, task.Title)), nil
}

// repoOf returns the main git repository root for folder, resolving linked worktrees back to the common repository.
func (s *Store) repoOf(ctx context.Context, cfg *config.Config, folder string) string {
	at := s.checkoutOf(ctx, cfg, folder)
	if at.linked() && filepath.Base(at.common) == ".git" {
		return filepath.Dir(at.common)
	}
	return at.top
}
