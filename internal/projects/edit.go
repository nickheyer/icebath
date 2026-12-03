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
	// anything is made, such as for the user's approval: its error is answered as it is and nothing is made; nil asks nothing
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
		return Project{}, errors.New("A project needs a folder. Name the folder of the work, such as ~/code/site.")
	}
	// Branches of the repository of the main folder, where the branches of the project's tasks are made
	heads := branches(ctx, folders[0])
	if slug != "" && heads[folded(slug)] {
		return Project{}, fmt.Errorf("%s can't be the slug of this project: its main folder %s is in a repository with a branch %s, so git "+
			"could not make the branches of its tasks, which start %s/. Choose another.", slug, fsx.Tilde(folders[0]), slug, slug)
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
// error the person reads for a slug taken, a folder another project holds, or two of its folders that nest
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
	made.ID = newID()
	for slices.ContainsFunc(projects, func(project Project) bool { return strings.EqualFold(project.ID, made.ID) }) {
		made.ID = newID()
	}
	return made, nil
}

// Asks the spec's question of the main folder before a project is made: outside the lock of the projects, as an answer of the user's can
// take minutes, once the project passes every check against the projects as they are now, so nothing they refuse is asked about. Once it
// is answered each folder is read again, so what is made is what was asked about: a folder gone or led elsewhere by a link since is
// refused; what changed among the projects meanwhile is checked again under the lock as the project is made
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
			return fmt.Errorf("The folder %s leads to %s now, which is not the folder asked about, so no project was made.", fsx.Tilde(folder),
				fsx.Tilde(again))
		}
	}
	return nil
}

// Slug of the board of tasks the text names among those features keep: an error the person reads when none is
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

// Why the folder can't join the project: a folder of a project already, the project itself among them, or one lying inside or holding a
// folder of the project; nil when it can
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
			return fmt.Errorf("The folder %s lies inside %s, a folder of %s already.", fsx.Tilde(folder), fsx.Tilde(kept.Path), project.Title())
		case holds(folder, kept.Path):
			return fmt.Errorf("The folder %s holds %s, a folder of %s already. Take that folder out first.", fsx.Tilde(folder),
				fsx.Tilde(kept.Path), project.Title())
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

// Takes the folder out of the project of the id, the folder itself left as it is; the next folder becomes the main one when it was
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
			return nil, fmt.Errorf("%s is the only folder of %s, and a project keeps at least one. Archive the project instead.",
				fsx.Tilde(folders[place].Path), projects[at].Title())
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

// Place of the folder the text names among the project's: the folder as this computer resolves it, else as it is written, so a folder gone
// from the disk can still be named
func matched(project Project, text string) (int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return -1, errors.New("Name the folder by its whole path, such as ~/code/site.")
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
		shown = append(shown, fsx.Tilde(folder.Path))
	}
	said := written
	if filepath.IsAbs(written) {
		said = fsx.Tilde(written)
	}
	return -1, fmt.Errorf("%s is not a folder of %s. Its folders are %s.", said, project.Title(), strs.And(shown))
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
		return unbound, fmt.Errorf("The boards of tasks could not all be read, so some may still be bound to %s: %w", what, listed)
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
// sessions are listed whole, as a session keeps its folder as it was given and the store matches a folder by its text alone; an ended one
// is built again too, as reopening it brings back the prompt it kept. A failure is only logged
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
		found, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: name, IncludeArchived: true, IncludeHidden: true,
			IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
		if err != nil {
			log.Debug().Str("profile", name).Err(err).Msg("A session's prompt was not built again after its project changed")
			continue
		}
		for _, session := range found {
			dir := strings.TrimSpace(session.GetDirectory())
			if dir == "" || !filepath.IsAbs(dir) {
				continue
			}
			if _, ok := real[dir]; !ok {
				real[dir] = fsx.Resolved(dir)
			}
			if !slices.ContainsFunc(folders, func(folder string) bool { return holds(folder, real[dir]) || holds(folder, dir) }) {
				continue
			}
			in, _ := within(before, dir, real[dir])
			out, _ := within(after, dir, real[dir])
			if in.ID != id && out.ID != id {
				continue
			}
			if _, err := store.RefreshPrompts(ctx, session.GetId()); err != nil {
				log.Debug().Str("session", session.GetId()).Err(err).Msg("A session's prompt was not built again after its project changed")
			}
		}
	}
}
