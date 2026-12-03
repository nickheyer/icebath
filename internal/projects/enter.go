package projects

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What moving a session into a project did
type Entered struct {
	// Folder the session works in now
	Folder string
	// It worked in a folder of the project already and stayed there
	Stayed bool
	// What happened, line by line, for the person
	Lines []string
}

// Moves the session of the profile of the settings into the main folder of the project, the folder of its commands with it wherever the
// place they run in reaches that folder, the lines of what happened saying where they start; a session in a folder of the project already
// stays. An error means the session did not move
func (p *Projects) Enter(ctx context.Context, cfg *config.Config, session string, project Project) (Entered, error) {
	projects, err := p.load()
	if err != nil {
		return Entered{}, err
	}
	at, err := index(projects, project.ID)
	if err != nil {
		return Entered{}, err
	}
	// The project as it stands now, which another window or icebath may have changed since the caller read it
	project = projects[at]
	if project.Archived {
		return Entered{}, fmt.Errorf("The project %s is archived, so no session moves into it. Restore it on /projects first.",
			project.Title())
	}
	if strings.TrimSpace(session) == "" {
		return Entered{}, errors.New("Name the session that moves into the project.")
	}
	store, err := p.sessions.Of(cfg)
	if err != nil {
		return Entered{}, err
	}
	found, err := store.Get(ctx, session)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return Entered{}, err
	case err != nil || found.GetProfile() != cfg.Profile():
		return Entered{}, fmt.Errorf("There is no session %s of %s. Your sessions are in /sessions.", session, cfg.Profile())
	}
	if directory := found.GetDirectory(); directory != "" {
		if in, ok := within(projects, directory, fsx.Resolved(directory)); ok && in.ID == project.ID {
			return Entered{Folder: directory, Stayed: true, Lines: []string{fmt.Sprintf("This session works in the project %s already, in %s.",
				project.Title(), fsx.Tilde(directory))}}, nil
		}
	}
	main := project.Main()
	if !fsx.IsDir(main) {
		return Entered{}, fmt.Errorf("The main folder %s of the project %s is gone from this computer. Make another of its folders the main "+
			"one, or add one, then try again.", fsx.Tilde(main), project.Title())
	}
	line, err := p.moved(ctx, cfg, store, session, found.GetDirectory(), main, project)
	if err != nil {
		return Entered{}, err
	}
	return Entered{Folder: main, Lines: []string{fmt.Sprintf("This session works in the project %s now, in %s.", project.Title(),
		fsx.Tilde(main)), line}}, nil
}

// What a session moving to another folder came to, as what follows sessions hears of it
type Moved struct {
	Session, From, To string
	// Git branch and repository root of the folder it works in now, and the id and name of the project the folder lies in, empty for none
	Branch, Root, Project, Title string
}

// Records the session's move to the folder with the folder's git facts, has its commands follow where the place they run in reaches it,
// and tells every feature: the projects' own hearing, and what hears of sessions that moved. The line the person is told of where its
// commands start
func (p *Projects) moved(ctx context.Context, cfg *config.Config, store sessions.Store, session, from, folder string, project Project) (string,
	error) {
	root := git.Root(ctx, folder, nil)
	branch, _ := git.Output(ctx, folder, nil, 5*time.Second, "branch", "--show-current")
	branch = strings.TrimSpace(branch)
	if err := store.Update(ctx, session, sessions.Change{Directory: &folder, GitBranch: &branch, GitRoot: &root}); err != nil {
		return "", err
	}
	// Its commands follow where the place they run in reaches the folder, and the person is told where they start
	followed := p.terminal.Follow(cfg, session, folder)
	// The session works in the folder from here on, so every feature hears of it
	p.Hooks().Changed(context.WithoutCancel(ctx))
	if p.moving != nil {
		p.moving(context.WithoutCancel(ctx), cfg, Moved{Session: session, From: from, To: folder, Branch: branch, Root: root, Project: project.ID,
			Title: project.Title()})
	}
	return followed.Line(), nil
}

// Moves a session of the profile of the settings to a folder under the rules of a person's /cd: a folder of this computer that is there,
// that the profile's guard of the tools lets be read, for a session whose folder no one else names, as a code editor names the folder of
// a session it shows and a session that works for another works where that one gave it. Near keeps the move to folders inside the one the
// session works in and those of the projects, as for a person in a chat app or an extension. Its commands follow, and every feature hears of
// it. An error says in words why it did not move
func (p *Projects) Move(ctx context.Context, cfg *config.Config, session, folder string, near bool) (Entered, error) {
	if strings.TrimSpace(session) == "" {
		return Entered{}, errors.New("Name the session that moves.")
	}
	store, err := p.sessions.Of(cfg)
	if err != nil {
		return Entered{}, err
	}
	found, err := store.Get(ctx, session)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return Entered{}, err
	case err != nil || found.GetProfile() != cfg.Profile():
		return Entered{}, fmt.Errorf("There is no session %s of %s. Your sessions are in /sessions.", session, cfg.Profile())
	}
	from := found.GetDirectory()
	folder = fsx.ExpandHome(strings.TrimSpace(folder))
	if !filepath.IsAbs(folder) && from != "" {
		folder = filepath.Join(from, folder)
	}
	switch {
	case !filepath.IsAbs(folder):
		return Entered{}, errors.New("Name the folder by its whole path, such as ~/code/site.")
	case sessions.Surface(found) == acp.Source:
		return Entered{}, fmt.Errorf("A code editor shows this session and names the folder it works in, so it stays in %s.", fsx.Tilde(from))
	case found.GetSource() == sessions.SourceSubagent:
		return Entered{}, fmt.Errorf("This session works for another session, in the folder that session gave it, so it stays in %s.",
			fsx.Tilde(from))
	case !fsx.IsDir(folder):
		return Entered{}, fmt.Errorf("There is no folder %s on this computer.", fsx.Tilde(folder))
	}
	folder = filepath.Clean(folder)
	real := fsx.Resolved(folder)
	if p.guard != nil {
		if refusal := p.guard(cfg, real); refusal != "" {
			return Entered{}, errors.New(strs.Full(refusal))
		}
	}
	projects, err := p.load()
	if err != nil {
		return Entered{}, err
	}
	project, inProject := within(projects, folder, real)
	if near && !inProject && (from == "" || !fsx.Within(real, fsx.Resolved(from))) {
		return Entered{}, fmt.Errorf("From here a session moves only into folders inside the one it works in, %s, or into a folder of a "+
			"project, and %s is neither. Move it from the terminal app, or add the folder to a project first.", fsx.Tilde(from),
			fsx.Tilde(folder))
	}
	if from != "" && fsx.Resolved(from) == real {
		return Entered{Folder: from, Stayed: true, Lines: []string{"This session works in " + fsx.Tilde(from) + " already."}}, nil
	}
	if !inProject {
		project = Project{}
	}
	line, err := p.moved(ctx, cfg, store, session, from, folder, project)
	if err != nil {
		return Entered{}, err
	}
	said := "This session works in " + fsx.Tilde(folder) + " now."
	if inProject {
		said = fmt.Sprintf("This session works in %s now, in the project %s.", fsx.Tilde(folder), project.Title())
	}
	return Entered{Folder: folder, Lines: []string{said, line}}, nil
}
