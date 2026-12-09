package projects

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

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
	// What happened, line by line, for the user
	Lines []string
}

// Enter moves the settings' profile session into the project's main folder, and its commands' folder too wherever their execution
// environment reaches that folder, with lines saying where they start. A session already in one of the project's folders stays. An error
// means the session did not move.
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
		return Entered{}, errors.New("Give the session to move into the project.")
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
		return Entered{}, fmt.Errorf("There is no session %s on the %s profile. Your sessions are in /sessions.", session, cfg.Profile())
	}
	if directory := found.GetDirectory(); directory != "" {
		if in, ok := within(projects, directory, fsx.Resolved(directory)); ok && in.ID == project.ID {
			return Entered{Folder: directory, Stayed: true, Lines: []string{fmt.Sprintf("This session works in the project %s already, in %s.",
				project.Title(), filepath.Clean(directory))}}, nil
		}
	}
	main := project.Main()
	if !fsx.IsDir(main) {
		return Entered{}, fmt.Errorf("The main folder %s for the project %s is missing from this computer. Set another folder as the "+
			"main folder, or add a folder, then try again.", filepath.Clean(main), project.Title())
	}
	line, err := p.moved(ctx, cfg, store, session, found.GetDirectory(), main, project)
	if err != nil {
		return Entered{}, err
	}
	return Entered{Folder: main, Lines: []string{fmt.Sprintf("This session works in the project %s now, in %s.", project.Title(),
		filepath.Clean(main)), line}}, nil
}

// What a session moving to another folder came to, as what follows sessions hears of it
type Moved struct {
	Session, From, To string
	// Git branch and repository root of the folder it works in now, and the id and name of the project the folder lies in, empty for none
	Branch, Root, Project, Title string
}

// Records the session's move to the folder, then the folder's git facts, has its commands follow where the place they run in reaches it,
// and tells every feature: the projects' own hearing, and what hears of sessions that moved. The line the user is told of where its
// commands start
func (p *Projects) moved(ctx context.Context, cfg *config.Config, store sessions.Store, session, from, folder string, project Project) (string,
	error) {
	// The move lands before the git probe runs, with the git facts of the folder left before it cleared, so a slow probe never holds it. The
	// probe's facts land only while the session is still in the folder under this move, so a later move is never given this folder's facts
	generation, err := store.SetDirectory(ctx, session, folder, "", "", true)
	if err != nil {
		return "", err
	}
	if generation == 0 {
		return "", sessions.ErrNotFound
	}
	root := git.Root(ctx, folder, nil)
	branch, _ := git.Output(ctx, folder, nil, 5*time.Second, "branch", "--show-current")
	branch = strings.TrimSpace(branch)
	if _, err := store.PublishGit(ctx, session, folder, generation, branch, root); err != nil {
		log.Warn().Str("session", session).Err(err).Msg("The git branch and repository of a session's new folder could not be recorded")
	}
	// Its commands follow where the place they run in reaches the folder, and the user is told where they start
	followed := p.terminal.Follow(cfg, session, folder)
	// The session works in the folder from here on, so every feature hears of it
	p.Hooks().Changed(context.WithoutCancel(ctx))
	if p.moving != nil {
		p.moving(context.WithoutCancel(ctx), cfg, Moved{Session: session, From: from, To: folder, Branch: branch, Root: root, Project: project.ID,
			Title: project.Title()})
	}
	return followed.Line(), nil
}

// Move moves a session in the settings' profile to a folder with the same rules as a user's /cd: an existing local folder that the
// profile's tool guard allows reading, for a session without a folder set by something else, the way a code editor sets its shown session's
// folder and a delegated session works where its parent sent it. Near limits the move to folders inside the session's working folder and
// the projects' folders, as for a chat app user or an extension. Its commands follow, and every feature is notified. An error says in words
// why it did not move.
func (p *Projects) Move(ctx context.Context, cfg *config.Config, session, folder string, near bool) (Entered, error) {
	if strings.TrimSpace(session) == "" {
		return Entered{}, errors.New("Give the session to move.")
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
		return Entered{}, fmt.Errorf("There is no session %s on the %s profile. Your sessions are in /sessions.", session, cfg.Profile())
	}
	from := found.GetDirectory()
	folder = fsx.ExpandHome(strings.TrimSpace(folder))
	if !filepath.IsAbs(folder) && from != "" {
		folder = filepath.Join(from, folder)
	}
	switch {
	case !filepath.IsAbs(folder):
		return Entered{}, errors.New("Give the folder as an absolute path, such as ~/code/site.")
	case sessions.Surface(found) == acp.Source:
		return Entered{}, fmt.Errorf("A code editor controls this session's folder, so it stays in %s.", filepath.Clean(from))
	case found.GetSource() == sessions.SourceSubagent:
		return Entered{}, fmt.Errorf("This session works for another session, in the folder that session gave it, so it stays in %s.",
			filepath.Clean(from))
	case !fsx.IsDir(folder):
		return Entered{}, fmt.Errorf("There is no folder %s on this computer.", filepath.Clean(folder))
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
		return Entered{}, fmt.Errorf("From here a session can only move into folders inside its current folder, %s, or into a project "+
			"folder, and %s is neither. Move it from the terminal app, or add the folder to a project first.", filepath.Clean(from),
			filepath.Clean(folder))
	}
	if from != "" && fsx.Resolved(from) == real {
		return Entered{Folder: from, Stayed: true, Lines: []string{"This session works in " + filepath.Clean(from) + " already."}}, nil
	}
	if !inProject {
		project = Project{}
	}
	line, err := p.moved(ctx, cfg, store, session, from, folder, project)
	if err != nil {
		return Entered{}, err
	}
	said := "This session works in " + filepath.Clean(folder) + " now."
	if inProject {
		said = fmt.Sprintf("This session works in %s now, in the project %s.", filepath.Clean(folder), project.Title())
	}
	return Entered{Folder: folder, Lines: []string{said, line}}, nil
}
