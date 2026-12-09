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

// What a new project is made of
type Spec struct {
	Name string
	// Slug it is named by, made from the name when empty
	Slug        string
	Description string
	Icon        string
	// Whole paths of its folders, a leading ~ standing for the home folder, the first its main folder
	Folders []string
	// Board of tasks bound to it once it is made, none when empty
	Board string
	// Asked with the main folder as it is kept, its links resolved, once every check the projects as they are allow passed and before
	// anything is made, such as for the user's approval: its error is answered as it is and nothing is made. nil asks nothing
	Allow func(main string) error
}

// Makes the project, and binds the spec's board to it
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
		return Project{}, errors.New("A project needs a folder. Give the work folder, such as ~/code/site.")
	}
	// Branches of the repository of the main folder, where the branches of the project's tasks are made
	heads := branches(ctx, folders[0])
	if slug != "" && heads[folded(slug)] {
		return Project{}, fmt.Errorf("%s can't be this project's slug: its main folder %s is in a repository with a branch %s, so git "+
			"could not create its task branches, which start with %s/. Choose another.", slug, filepath.Clean(folders[0]), slug, slug)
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
			failed = fmt.Errorf("The board %s was not bound to the project %s: %w", board, made.Title(), err)
		}
	}
	p.after(ctx, Project{}, made)
	return made, failed
}

// The project made among the projects of its folders and its slug, the slug made from its name when empty, its id drawn and made now: an
// error the user reads for a slug taken, a folder another project holds, or two of its folders that nest
func shape(projects []Project, made Project, folders []string, slug string, heads map[string]bool) (Project, error) {
	made.Slug = slug
	if made.Slug == "" {
		made.Slug = unique(projects, slugify(made.Name), heads)
	} else if at := slugged(projects, made.Slug); at >= 0 && projects[at].Archived {
		return Project{}, fmt.Errorf("The slug %s is taken by the archived project %s. Choose another, or delete that project first.", made.Slug,
			projects[at].Title())
	} else if at >= 0 {
		return Project{}, fmt.Errorf("The slug %s is taken by the project %s. Choose another.", made.Slug, projects[at].Title())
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

// allowed asks the spec's question about the main folder before a project is created. It asks outside the projects lock, because the user
// can take minutes to answer, and only after the project passes every check against the current projects, so nothing refused is asked
// about. After the answer, each folder is read again so the created project matches what was asked: a folder that disappeared or now
// leads elsewhere through a link is refused. Changes to the projects in the meantime are checked again under the lock while the project
// is created.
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
			return fmt.Errorf("The folder %s now resolves to %s, which is a different folder, so no project was created.", filepath.Clean(folder),
				filepath.Clean(again))
		}
	}
	return nil
}

// Slug of the board of tasks the text names among those features keep: an error the user reads when none is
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

// admit returns why the folder can't join the project: it already belongs to a project, this project included, or it lies inside or
// contains one of the project's folders. It is nil when the folder can join.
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
			return fmt.Errorf("The folder %s is inside %s, which already belongs to %s.", filepath.Clean(folder), filepath.Clean(kept.Path), project.Title())
		case holds(folder, kept.Path):
			return fmt.Errorf("The folder %s contains %s, which already belongs to %s. Remove that folder first.", filepath.Clean(folder),
				filepath.Clean(kept.Path), project.Title())
		}
	}
	return nil
}

// Fields of a project to change, nil keeping what it holds
type Change struct {
	Name, Description, Icon *string
}

// Changes the fields of the project of the id that the change sets
func (p *Projects) Update(ctx context.Context, id string, change Change) (Project, error) {
	if change.Name == nil && change.Description == nil && change.Icon == nil {
		return Project{}, errors.New("There is nothing to change: give a name, what it is for or a mark.")
	}
	var name, description, icon string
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
		changed = projects[at]
		return projects, nil
	}); err != nil {
		return Project{}, err
	}
	p.after(ctx, was, changed)
	return changed, nil
}

// Adds the folder, a whole path, to the project of the id with its label, as its main folder when asked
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

// RemoveFolder removes the folder from the project with the id, and leaves the folder itself unchanged. When it was the main folder, the
// next folder becomes the main one.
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
			return nil, fmt.Errorf("%s is the only folder in %s, and a project needs at least one folder. Archive the project instead.",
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

// Makes the folder of the project of the id its main folder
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

// Gives the folder of the project of the id the label, such as web, or none for an empty one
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

// matched returns the index of the text's folder among the project's folders: the folder as this computer resolves it, otherwise as
// written, so a folder missing from the disk can still be given.
func matched(project Project, text string) (int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return -1, errors.New("Give the folder as an absolute path, such as ~/code/site.")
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
	return -1, fmt.Errorf("%s is not a folder in %s. Its folders are %s.", said, project.Title(), strs.And(shown))
}

// What archiving or restoring a project did: the project as kept, the boards that were bound to it, and the profiles that worked in it
type Archived struct {
	Project          Project
	Boards, Profiles []string
}

// Archives the project of the id, its boards bound to no project and no profile working in it any longer, or restores it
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
			return nil, fmt.Errorf("The project %s is archived already.", projects[at].Title())
		case !archive && !projects[at].Archived:
			return nil, fmt.Errorf("The project %s is not archived.", projects[at].Title())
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

// Deletes the archived project of the id for good, its folders and the tasks linked to it left as they are
func (p *Projects) Delete(ctx context.Context, id string) error {
	var gone Project
	if _, err := p.change(ctx, func(projects []Project) ([]Project, error) {
		at, err := index(projects, id)
		if err != nil {
			return nil, err
		}
		if !projects[at].Archived {
			return nil, fmt.Errorf("The project %s is not archived. Archive it first: only an archived project is deleted.", projects[at].Title())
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

// Binds the board of tasks of the slug to the project of the id, which must not be archived, or to none for an empty id
func (p *Projects) Bind(ctx context.Context, board, id string) error {
	if id = strings.TrimSpace(id); id == "" {
		return p.Hooks().Bind(ctx, board, "")
	}
	// Under the lock, so no other window or icebath archives the project before the board is bound to it
	return p.holding(ctx, func() error {
		project, err := p.live(id)
		if err != nil {
			return err
		}
		return p.Hooks().Bind(ctx, board, project.ID)
	})
}

// Binds every board of tasks bound to the project of the id to none, each only while it is still bound to it, so a board another window
// bound to another project since the boards were listed stays bound to that one: the boards let go of, and an error naming those still
// bound to it, or saying the boards could not all be read, which calls the project as what words it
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
		return unbound, fmt.Errorf("The board %s is still bound to %s: %w", stuck[0], what, cause)
	case len(stuck) > 1:
		return unbound, fmt.Errorf("The boards %s are still bound to %s: %w", strs.And(stuck), what, cause)
	case listed != nil:
		return unbound, fmt.Errorf("Some task boards could not be read, so some may still be bound to %s: %w", what, listed)
	}
	return unbound, nil
}

// Has no profile work in the project any longer, whether its setting names the project by its id or, written by hand, by its slug or name:
// the profiles that did
func (p *Projects) forget(project Project) []string {
	names, err := profile.Names(p.config)
	if err != nil {
		log.Debug().Str("project", project.ID).Err(err).Msg("The profiles working in a project were not read as it went")
		return nil
	}
	var cleared []string
	for _, name := range names {
		cfg := p.config.In(name)
		if !project.answers(cfg.GetString(projectsconfig.Active)) {
			continue
		}
		if err := cfg.Set(projectsconfig.Active, ""); err != nil {
			log.Debug().Str("profile", name).Str("project", project.ID).Err(err).Msg("A profile still works in a project that went")
			continue
		}
		cleared = append(cleared, name)
	}
	return cleared
}

// What follows a change of a project, as it was and as it is now, the one empty for a project made or deleted: the prompts of the sessions
// it holds or held built again, and every feature told
func (p *Projects) after(ctx context.Context, was, now Project) {
	ctx = context.WithoutCancel(ctx)
	p.refresh(ctx, was, now)
	p.Hooks().Changed(ctx)
}

// Has every session of every profile whose project the change made a difference to build its prompt again, so it names its project as it
// stands now: each session in a folder of the project as it was or as it is, whose project, read as Of reads it, was or is this one. The
// store names the folders the sessions of each profile recorded, archived ones included, each as the sessions keep it, and only the
// sessions of a folder whose project was or is this one are read, each under its own folder, as the store matches a folder by its text
// alone. An ended one is built again too, as reopening it brings back the prompt it kept. A failure is only logged
func (p *Projects) refresh(ctx context.Context, was, now Project) {
	store, err := p.sessions.Current()
	if err != nil {
		log.Debug().Err(err).Msg("A session's prompt was not built again after its project changed")
		return
	}
	names, err := profile.Names(p.config)
	if err != nil {
		log.Debug().Err(err).Msg("A session's prompt was not built again after its project changed")
		return
	}
	projects, err := p.load()
	if err != nil {
		log.Debug().Err(err).Msg("A session's prompt was not built again after its project changed")
		return
	}
	// The other projects as they stand, with the project as it was and with it as it is now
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
	// Folder of each session with its links resolved, by the folder as the sessions keep it
	real := map[string]string{}
	for _, name := range names {
		kept, err := store.Folders(ctx, name, true)
		if err != nil {
			log.Debug().Str("profile", name).Err(err).Msg("A session's prompt was not built again after its project changed")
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
				log.Debug().Str("profile", name).Str("folder", folder.Path).Err(err).Msg("A session's prompt was not built again after its project changed")
				continue
			}
			for _, session := range found {
				// The folders under this one come back too, and each of them is read under its own entry
				if session.GetDirectory() != folder.Path {
					continue
				}
				if _, _, err := store.RefreshPrompts(ctx, session.GetId()); err != nil {
					log.Debug().Str("session", session.GetId()).Err(err).Msg("A session's prompt was not built again after its project changed")
				}
			}
		}
	}
}
