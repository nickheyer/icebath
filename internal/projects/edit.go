package projects

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	projectsconfig "github.com/nickheyer/icebath/v2/internal/projects/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Spec defines parameters for creating a project.
type Spec struct {
	Name string
	// Slug identifies the project in commands and branches; derived from Name if empty.
	Slug        string
	Description string
	Icon        string
	// Color is an optional accent color such as #4f8cff.
	Color string
	// Folders are absolute paths (leading ~ allowed), with the first entry as the main folder.
	Folders []string
	// Board is an optional task board slug to bind to the created project.
	Board string
	// Allow runs after validation with the resolved main folder to confirm creation; nil skips confirmation.
	Allow func(main string) error
}

// Create validates spec, creates the project, and binds any requested board.
func (p *Projects) Create(ctx context.Context, spec Spec) (Project, error) {
	made := Project{}
	var err error
	if made.Name, err = named(spec.Name); err != nil {
		return Project{}, err
	}
	if made.Description, err = about(spec.Description); err != nil {
		return Project{}, err
	}
	if made.Icon, err = mark(spec.Icon); err != nil {
		return Project{}, err
	}
	if made.Color, err = colorOf(spec.Color); err != nil {
		return Project{}, err
	}
	slug := ""
	if strings.TrimSpace(spec.Slug) != "" {
		if slug, err = Slug(spec.Slug); err != nil {
			return Project{}, err
		}
	}
	var folders []string
	for _, text := range spec.Folders {
		if strings.TrimSpace(text) == "" {
			continue
		}
		folder, err := folderOf(text)
		if err != nil {
			return Project{}, err
		}
		if !slices.ContainsFunc(folders, func(kept string) bool { return key(kept) == key(folder) }) {
			folders = append(folders, folder)
		}
	}
	if len(folders) == 0 {
		return Project{}, errors.New("A project requires at least one folder, such as ~/code/site.")
	}
	// Local git branches in the main folder's repository, which reserve matching branch prefixes.
	heads := branches(ctx, folders[0])
	if slug != "" && heads[folded(slug)] {
		return Project{}, fmt.Errorf("%s cannot be used as the project slug because its main folder %s is in a git repository with a branch named %s, "+
			"which prevents creating %s/ task branches. Choose another slug.", slug, filepath.Clean(folders[0]), slug, slug)
	}
	board := strings.TrimSpace(spec.Board)
	if board != "" {
		if board, err = p.board(board); err != nil {
			return Project{}, err
		}
	}
	if spec.Allow != nil {
		if err := p.allowed(made, folders, slug, heads, spec.Allow); err != nil {
			return Project{}, err
		}
	}
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		shaped, err := shape(projects, made, folders, slug, heads)
		if err != nil {
			return nil, err
		}
		made = shaped
		return append(projects, made), nil
	}); err != nil {
		return Project{}, err
	}
	ctx = context.WithoutCancel(ctx)
	var failed error
	if board != "" {
		if err := p.Bind(ctx, board, made.ID); err != nil {
			failed = fmt.Errorf("Failed to bind board %s to project %s: %w", board, made.Title(), err)
		}
	}
	p.after(ctx, Project{}, made)
	return made, failed
}

// shape constructs and validates a new Project against existing projects and repository branches.
func shape(projects []Project, made Project, folders []string, slug string, heads map[string]bool) (Project, error) {
	made.Slug = slug
	if made.Slug == "" {
		made.Slug = unique(projects, slugify(made.Name), heads)
	} else if at := slugged(projects, made.Slug); at >= 0 && projects[at].Archived {
		return Project{}, fmt.Errorf("The slug %s is already used by archived project %s. Choose another slug or delete that project first.", made.Slug,
			projects[at].Title())
	} else if at >= 0 {
		return Project{}, fmt.Errorf("The slug %s is already used by project %s. Choose another slug.", made.Slug, projects[at].Title())
	}
	now := time.Now().UTC().Truncate(time.Second)
	made.Created, made.Folders = now, nil
	for _, folder := range folders {
		if err := admit(projects, made, folder); err != nil {
			return Project{}, err
		}
		made.Folders = append(made.Folders, Folder{Path: folder, Added: now})
	}
	made.ID = projectID()
	for slices.ContainsFunc(projects, func(project Project) bool { return strings.EqualFold(project.ID, made.ID) }) {
		made.ID = projectID()
	}
	return made, nil
}

// allowed runs spec.Allow outside the project lock after pre-validation, then re-verifies folder resolution.
func (p *Projects) allowed(made Project, folders []string, slug string, heads map[string]bool,
	allow func(main string) error) error {
	projects, err := p.load()
	if err != nil {
		return err
	}
	if _, err := shape(projects, made, folders, slug, heads); err != nil {
		return err
	}
	if err := allow(folders[0]); err != nil {
		return err
	}
	for _, folder := range folders {
		again, err := folderOf(folder)
		switch {
		case err != nil:
			return err
		case key(again) != key(folder):
			return fmt.Errorf("Folder %s now resolves to %s, so project creation was canceled.", filepath.Clean(folder),
				filepath.Clean(again))
		}
	}
	return nil
}

// board resolves a task board slug case-insensitively across registered board hooks.
func (p *Projects) board(text string) (string, error) {
	boards, err := p.Hooks().Boards()
	var known []string
	for _, board := range boards {
		if strings.EqualFold(board.Slug, text) {
			return board.Slug, nil
		}
		known = append(known, board.Slug)
	}
	return "", noBoard(text, known, err)
}

// admit checks whether folder can be added to project without overlapping or nesting existing project folders.
func admit(projects []Project, project Project, folder string) error {
	for _, other := range projects {
		for _, kept := range other.Folders {
			if key(kept.Path) == key(folder) {
				return &Taken{Folder: kept.Path, Project: other}
			}
		}
	}
	for _, kept := range project.Folders {
		switch {
		case key(kept.Path) == key(folder):
			return &Taken{Folder: kept.Path, Project: project}
		case holds(kept.Path, folder):
			return fmt.Errorf("Folder %s is inside %s, which already belongs to %s.", filepath.Clean(folder), filepath.Clean(kept.Path), project.Title())
		case holds(folder, kept.Path):
			return fmt.Errorf("Folder %s contains %s, which already belongs to %s. Remove that folder first.", filepath.Clean(folder),
				filepath.Clean(kept.Path), project.Title())
		}
	}
	return nil
}

// Change specifies project fields to update; nil fields are left unchanged.
type Change struct {
	Name, Description, Icon, Color *string
}

// Update applies non-nil fields in change to the project with the given ID.
func (p *Projects) Update(ctx context.Context, id string, change Change) (Project, error) {
	if change.Name == nil && change.Description == nil && change.Icon == nil && change.Color == nil {
		return Project{}, errors.New("Specify a name, description, icon, or color to update.")
	}
	var name, description, icon, color string
	var err error
	if change.Name != nil {
		if name, err = named(*change.Name); err != nil {
			return Project{}, err
		}
	}
	if change.Description != nil {
		if description, err = about(*change.Description); err != nil {
			return Project{}, err
		}
	}
	if change.Icon != nil {
		if icon, err = mark(*change.Icon); err != nil {
			return Project{}, err
		}
	}
	if change.Color != nil {
		if color, err = colorOf(*change.Color); err != nil {
			return Project{}, err
		}
	}
	var was, changed Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		was = copied(projects[at : at+1])[0]
		if change.Name != nil {
			projects[at].Name = name
		}
		if change.Description != nil {
			projects[at].Description = description
		}
		if change.Icon != nil {
			projects[at].Icon = icon
		}
		if change.Color != nil {
			projects[at].Color = color
		}
		changed = projects[at]
		return projects, nil
	}); err != nil {
		return Project{}, err
	}
	p.after(ctx, was, changed)
	return changed, nil
}

// AddFolder appends path (or prepends it if main is true) with an optional label to the project.
func (p *Projects) AddFolder(ctx context.Context, id, path, label string, main bool) (Project, error) {
	folder, err := folderOf(path)
	if err != nil {
		return Project{}, err
	}
	if label, err = labelOf(label); err != nil {
		return Project{}, err
	}
	var was, changed Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		was = copied(projects[at : at+1])[0]
		if err := admit(projects, projects[at], folder); err != nil {
			return nil, err
		}
		added := Folder{Path: folder, Label: label, Added: time.Now().UTC().Truncate(time.Second)}
		if main {
			projects[at].Folders = append([]Folder{added}, projects[at].Folders...)
		} else {
			projects[at].Folders = append(projects[at].Folders, added)
		}
		changed = projects[at]
		return projects, nil
	}); err != nil {
		return Project{}, err
	}
	p.after(ctx, was, changed)
	return changed, nil
}

// RemoveFolder detaches a folder from the project without modifying disk contents.
func (p *Projects) RemoveFolder(ctx context.Context, id, path string) (Project, error) {
	var was, changed Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		was = copied(projects[at : at+1])[0]
		place, err := matched(projects[at], path)
		if err != nil {
			return nil, err
		}
		folders := projects[at].Folders
		if len(folders) == 1 {
			return nil, fmt.Errorf("%s is the only folder in %s, and a project requires at least one folder. Archive the project instead.",
				filepath.Clean(folders[place].Path), projects[at].Title())
		}
		projects[at].Folders = slices.Delete(folders, place, place+1)
		changed = projects[at]
		return projects, nil
	}); err != nil {
		return Project{}, err
	}
	p.after(ctx, was, changed)
	return changed, nil
}

// SetMain promotes an existing project folder to be the main folder.
func (p *Projects) SetMain(ctx context.Context, id, path string) (Project, error) {
	var was, changed Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		was = copied(projects[at : at+1])[0]
		place, err := matched(projects[at], path)
		if err != nil {
			return nil, err
		}
		folders := projects[at].Folders
		main := folders[place]
		projects[at].Folders = append([]Folder{main}, slices.Delete(folders, place, place+1)...)
		changed = projects[at]
		return projects, nil
	}); err != nil {
		return Project{}, err
	}
	p.after(ctx, was, changed)
	return changed, nil
}

// Label updates the label on an existing project folder.
func (p *Projects) Label(ctx context.Context, id, path, label string) (Project, error) {
	label, err := labelOf(label)
	if err != nil {
		return Project{}, err
	}
	var was, changed Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		was = copied(projects[at : at+1])[0]
		place, err := matched(projects[at], path)
		if err != nil {
			return nil, err
		}
		projects[at].Folders[place].Label = label
		changed = projects[at]
		return projects, nil
	}); err != nil {
		return Project{}, err
	}
	p.after(ctx, was, changed)
	return changed, nil
}

// matched locates a folder in project by resolved path or raw cleaned path.
func matched(project Project, text string) (int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return -1, errors.New("Provide the folder as an absolute path, such as ~/code/site.")
	}
	written := filepath.Clean(expanded(text))
	candidates := []string{written}
	if folder, err := folderOf(text); err == nil {
		candidates = []string{folder, written}
	}
	for _, candidate := range candidates {
		if place := slices.IndexFunc(project.Folders, func(folder Folder) bool { return key(folder.Path) == key(candidate) }); place >= 0 {
			return place, nil
		}
	}
	shown := make([]string, 0, len(project.Folders))
	for _, folder := range project.Folders {
		shown = append(shown, filepath.Clean(folder.Path))
	}
	said := written
	if filepath.IsAbs(written) {
		said = filepath.Clean(written)
	}
	return -1, fmt.Errorf("%s is not a folder in %s. Current folders: %s.", said, project.Title(), strs.And(shown))
}

// Archived summarizes the project state and unbound resources after archiving or restoring.
type Archived struct {
	Project          Project
	Boards, Profiles []string
}

// Archive archives or restores a project, unbinding boards and clearing active profile references when archiving.
func (p *Projects) Archive(ctx context.Context, id string, archive bool) (Archived, error) {
	var done Archived
	var was Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		switch {
		case archive && projects[at].Archived:
			return nil, fmt.Errorf("Project %s is already archived.", projects[at].Title())
		case !archive && !projects[at].Archived:
			return nil, fmt.Errorf("Project %s is not archived.", projects[at].Title())
		}
		was = copied(projects[at : at+1])[0]
		projects[at].Archived = archive
		done.Project = projects[at]
		return projects, nil
	}); err != nil {
		return Archived{}, err
	}
	ctx = context.WithoutCancel(ctx)
	var err error
	if archive {
		done.Boards, err = p.unbind(ctx, done.Project.ID, "the archived project "+done.Project.Title())
		done.Profiles = p.forget(done.Project)
	}
	p.after(ctx, was, done.Project)
	return done, err
}

// Delete permanently removes an archived project while leaving folders and linked tasks intact.
func (p *Projects) Delete(ctx context.Context, id string) error {
	var gone Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		if !projects[at].Archived {
			return nil, fmt.Errorf("Project %s is not archived. Archive it before deleting.", projects[at].Title())
		}
		gone = projects[at]
		return slices.Delete(projects, at, at+1), nil
	}); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	_, err := p.unbind(ctx, gone.ID, "the deleted project "+gone.Title())
	p.forget(gone)
	p.after(ctx, gone, Project{})
	return err
}

// Bind associates a task board with an unarchived project, or clears the binding when id is empty.
func (p *Projects) Bind(ctx context.Context, board, id string) error {
	if id = strings.TrimSpace(id); id == "" {
		return p.Hooks().Bind(ctx, board, "")
	}
	// Lock projects so the target project cannot be archived concurrently.
	return p.holding(ctx, func() error {
		project, err := p.live(id)
		if err != nil {
			return err
		}
		return p.Hooks().Bind(ctx, board, project.ID)
	})
}

// unbind detaches all boards bound to project id and returns unbound slugs plus any errors.
func (p *Projects) unbind(ctx context.Context, id, what string) ([]string, error) {
	boards, listed := p.Boards(id)
	var unbound, stuck []string
	var cause error
	for _, board := range boards {
		freed, err := p.Hooks().Unbind(ctx, board.Slug, id)
		if err != nil {
			stuck = append(stuck, board.Slug)
			if cause == nil {
				cause = err
			}
			continue
		}
		if freed {
			unbound = append(unbound, board.Slug)
		}
	}
	switch {
	case len(stuck) == 1:
		return unbound, fmt.Errorf("Board %s is still bound to %s: %w", stuck[0], what, cause)
	case len(stuck) > 1:
		return unbound, fmt.Errorf("Boards %s are still bound to %s: %w", strs.And(stuck), what, cause)
	case listed != nil:
		return unbound, fmt.Errorf("Some task boards could not be read and may still be bound to %s: %w", what, listed)
	}
	return unbound, nil
}

// forget clears active project settings across profiles that reference the archived or deleted project.
func (p *Projects) forget(project Project) []string {
	names, err := profile.Names(p.config)
	if err != nil {
		log.Debug().Str("project", project.ID).Err(err).Msg("Failed to list profiles while clearing deleted project references")
		return nil
	}
	var cleared []string
	for _, name := range names {
		cfg := p.config.In(name)
		if !project.answers(cfg.GetString(projectsconfig.Active)) {
			continue
		}
		if err := cfg.Set(projectsconfig.Active, ""); err != nil {
			log.Debug().Str("profile", name).Str("project", project.ID).Err(err).Msg("Failed to clear active project reference from profile")
			continue
		}
		cleared = append(cleared, name)
	}
	return cleared
}

// after refreshes affected session prompts and notifies project hooks after a mutation.
func (p *Projects) after(ctx context.Context, was, now Project) {
	ctx = context.WithoutCancel(ctx)
	p.refresh(ctx, was, now)
	p.Hooks().Changed(ctx)
}

// refresh rebuilds prompts for sessions affected by the project change.
func (p *Projects) refresh(ctx context.Context, was, now Project) {
	names, err := profile.Names(p.config)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to refresh session prompts after project update")
		return
	}
	projects, err := p.load()
	if err != nil {
		log.Debug().Err(err).Msg("Failed to refresh session prompts after project update")
		return
	}
	// Construct before/after project slices for membership comparison.
	id := cmp.Or(now.ID, was.ID)
	others := slices.DeleteFunc(projects, func(project Project) bool { return project.ID == id })
	before, after := slices.Clone(others), slices.Clone(others)
	if was.ID != "" {
		before = append(before, was)
	}
	if now.ID != "" {
		after = append(after, now)
	}
	folders := append(was.paths(), now.paths()...)
	// Cache resolved symlink paths by stored directory string.
	real := map[string]string{}
	for _, name := range names {
		store, err := p.sessions.Of(p.config.In(name))
		if err != nil {
			log.Debug().Str("profile", name).Err(err).Msg("Failed to refresh session prompts after project update")
			continue
		}
		kept, err := store.Folders(ctx, name, true)
		if err != nil {
			log.Debug().Str("profile", name).Err(err).Msg("Failed to refresh session prompts after project update")
			continue
		}
		for _, folder := range kept {
			dir := strings.TrimSpace(folder.Path)
			if dir == "" || !filepath.IsAbs(dir) {
				continue
			}
			if _, ok := real[dir]; !ok {
				real[dir] = fsx.Resolved(dir)
			}
			if !slices.ContainsFunc(folders, func(path string) bool { return holds(path, real[dir]) || holds(path, dir) }) {
				continue
			}
			in, _ := within(before, dir, real[dir])
			out, _ := within(after, dir, real[dir])
			if in.ID != id && out.ID != id {
				continue
			}
			found, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: name, Directory: folder.Path, IncludeArchived: true,
				IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
			if err != nil {
				log.Debug().Str("profile", name).Str("folder", folder.Path).Err(err).Msg("Failed to refresh session prompts after project update")
				continue
			}
			for _, session := range found {
				// Child directory sessions are refreshed under their own directory entry.
				if session.GetDirectory() != folder.Path {
					continue
				}
				if _, _, err := store.RefreshPrompts(ctx, session.GetId()); err != nil {
					log.Debug().Str("session", session.GetId()).Err(err).Msg("Failed to refresh session prompts after project update")
				}
			}
		}
	}
}
