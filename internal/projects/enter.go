package projects

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Entered describes the result of moving a session into a project or directory.
type Entered struct {
	// Folder is the session's resulting working directory.
	Folder string
	// Stayed is true if the session was already in the target location.
	Stayed bool
	// Lines contains user-facing summary lines.
	Lines []string
}

// Enter moves a session in cfg's profile into the project's main folder unless it is already in one of the project's folders.
func (p *Projects) Enter(ctx context.Context, cfg *config.Config, session string, project Project) (Entered, error) {
	projects, err := p.load()
	if err != nil {
		return Entered{}, err
	}
	at, err := index(projects, project.ID)
	if err != nil {
		return Entered{}, err
	}
	// Reload in case another process updated the project concurrently.
	project = projects[at]
	if project.Archived {
		return Entered{}, fmt.Errorf("Project %s is archived, so sessions cannot move into it. Restore it in /projects first.",
			project.Name)
	}
	if strings.TrimSpace(session) == "" {
		return Entered{}, errors.New("Specify a session to move into the project.")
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
		return Entered{}, fmt.Errorf("Session %s was not found in the %s profile. Check /sessions.", session, cfg.Profile())
	}
	if directory := found.GetDirectory(); directory != "" {
		if in, ok := within(projects, directory, fsx.Resolved(directory)); ok && in.ID == project.ID {
			return Entered{Folder: directory, Stayed: true, Lines: []string{fmt.Sprintf("This session is already in project %s, in %s.",
				project.Name, filepath.Clean(directory))}}, nil
		}
	}
	main := project.Main()
	if !fsx.IsDir(main) {
		return Entered{}, fmt.Errorf("Main folder %s for project %s does not exist on this computer. Set another main folder or "+
			"add a folder, then try again.", filepath.Clean(main), project.Name)
	}
	line, err := p.moved(ctx, cfg, store, session, found.GetDirectory(), main, project, true)
	if err != nil {
		return Entered{}, err
	}
	return Entered{Folder: main, Lines: []string{fmt.Sprintf("Moved session to project %s, in %s.", project.Name,
		filepath.Clean(main)), line}}, nil
}

// Moved describes a session directory change for event listeners.
type Moved struct {
	Session, From, To string
	// Git branch and repository root of the target folder, empty when unknown.
	Branch, Root string
	// ID and name of the project the session moved into, empty outside a project.
	Project, Name string
}

// moved updates the session directory, records git metadata for a folder on this computer (local), updates terminal tracking, and
// notifies hooks. A folder only the command sandbox or remote machine sees is never probed here.
func (p *Projects) moved(ctx context.Context, cfg *config.Config, store sessions.Store, session, from, folder string, project Project,
	local bool) (string, error) {
	// Record the directory change first and guard git metadata updates with the returned generation.
	generation, err := store.SetDirectory(ctx, session, folder, "", "", true)
	if err != nil {
		return "", err
	}
	if generation == 0 {
		return "", sessions.ErrNotFound
	}
	var root, branch string
	if local {
		root = git.Root(ctx, folder, nil)
		branch, _ = git.Output(ctx, folder, nil, 5*time.Second, "branch", "--show-current")
		branch = strings.TrimSpace(branch)
		if _, err := store.PublishGit(ctx, session, folder, generation, branch, root); err != nil {
			log.Warn().Str("session", session).Err(err).Msg("Failed to record git branch and repository for moved session")
		}
	}
	// Update terminal working directory tracking.
	followed := p.terminal.Follow(cfg, session, folder)
	// Notify project hooks and session move listeners.
	p.Hooks().Changed(context.WithoutCancel(ctx))
	if p.moving != nil {
		p.moving(context.WithoutCancel(ctx), cfg, Moved{Session: session, From: from, To: folder, Branch: branch, Root: root, Project: project.ID,
			Name: project.Name})
	}
	return followed.Line(), nil
}

// Move moves a session in cfg's profile to folder, enforcing path guards and optional scope restrictions.
func (p *Projects) Move(ctx context.Context, cfg *config.Config, session, folder string, near bool) (Entered, error) {
	if strings.TrimSpace(session) == "" {
		return Entered{}, errors.New("Specify a session to move.")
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
		return Entered{}, fmt.Errorf("Session %s was not found in the %s profile. Check /sessions.", session, cfg.Profile())
	}
	from := found.GetDirectory()
	switch {
	case sessions.Surface(found) == acp.Source:
		return Entered{}, fmt.Errorf("A code editor manages this session's folder, so it must remain in %s.", filepath.Clean(from))
	case found.GetSource() == sessions.SourceSubagent:
		return Entered{}, fmt.Errorf("This subagent session must remain in its assigned folder %s.", filepath.Clean(from))
	}
	// The session's own settings name its command backend, which a per-session override may have changed.
	if elsewhere, ok, err := p.sandboxFolder(sessions.Settings(cfg, found), from, strings.TrimSpace(folder)); err != nil || ok {
		if err != nil {
			return Entered{}, err
		}
		return p.movedElsewhere(ctx, cfg, store, session, from, elsewhere, near)
	}
	folder = fsx.ExpandHome(strings.TrimSpace(folder))
	if !filepath.IsAbs(folder) && from != "" {
		folder = filepath.Join(from, folder)
	}
	switch {
	case !filepath.IsAbs(folder):
		return Entered{}, errors.New("Provide the folder as an absolute path, such as ~/code/site.")
	case !fsx.IsDir(folder):
		return Entered{}, fmt.Errorf("Folder %s does not exist on this computer.", filepath.Clean(folder))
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
		return Entered{}, fmt.Errorf("From here, a session can only move inside its current folder %s or into a project "+
			"folder, and %s is neither. Move it from your icebath client, or add the folder to a project first.", filepath.Clean(from),
			filepath.Clean(folder))
	}
	if from != "" && fsx.Resolved(from) == real {
		return Entered{Folder: from, Stayed: true, Lines: []string{"This session is already in " + filepath.Clean(from) + "."}}, nil
	}
	if !inProject {
		project = Project{}
	}
	line, err := p.moved(ctx, cfg, store, session, from, folder, project, true)
	if err != nil {
		return Entered{}, err
	}
	said := "Moved session to " + filepath.Clean(folder) + "."
	if inProject {
		said = fmt.Sprintf("Moved session to %s in project %s.", filepath.Clean(folder), project.Name)
	}
	return Entered{Folder: folder, Lines: []string{said, line}}, nil
}

// remoteFolder is the refusal for a folder a remote command backend cannot take.
const remoteFolder = "A folder on the remote machine is written as an absolute path or starts with ~, such as ~/code/site."

// sandboxFolder decides whether folder names a directory only the profile's command backend sees: on a remote backend every folder
// does, written as an absolute POSIX path or starting with ~ and never checked or expanded here; on a container backend an absolute
// POSIX path the mount of from does not cover is the sandbox's own folder. It reports false for a folder on this computer, which the
// caller checks as usual, and an error for a remote folder in any other shape.
func (p *Projects) sandboxFolder(cfg *config.Config, from, folder string) (string, bool, error) {
	if p.terminal == nil {
		return "", false, nil
	}
	backend, err := p.terminal.Configured(cfg)
	if err != nil {
		return "", false, nil
	}
	switch {
	case backend.Remote:
		switch {
		case folder == "~":
			return folder, true, nil
		case strings.HasPrefix(folder, "~/"):
			return "~/" + strings.TrimPrefix(path.Clean(strings.TrimPrefix(folder, "~/")), "./"), true, nil
		case strings.HasPrefix(folder, "/"):
			return path.Clean(folder), true, nil
		}
		return "", false, errors.New(remoteFolder)
	case backend.Container && strings.HasPrefix(folder, "/"):
		host, sandbox := "", ""
		if backend.Mount != nil {
			host, sandbox = backend.Mount(cfg, from)
		}
		if host == "" || terminal.TranslateMounted(folder, host, sandbox) == "" {
			return path.Clean(folder), true, nil
		}
	}
	return "", false, nil
}

// movedElsewhere moves a session to a folder only its command backend sees. Nothing here can check the folder, resolve links in it,
// or read its git state, so it is compared as written and belongs to no project.
func (p *Projects) movedElsewhere(ctx context.Context, cfg *config.Config, store sessions.Store, session, from, folder string,
	near bool) (Entered, error) {
	if from == folder {
		return Entered{Folder: from, Stayed: true, Lines: []string{"This session is already in " + folder + "."}}, nil
	}
	if near && (from == "" || folder != from && !strings.HasPrefix(folder, strings.TrimSuffix(from, "/")+"/")) {
		return Entered{}, fmt.Errorf("From here, a session can only move inside its current folder %s, and %s is not inside it. Move it "+
			"from your icebath client instead.", from, folder)
	}
	line, err := p.moved(ctx, cfg, store, session, from, folder, Project{}, false)
	if err != nil {
		return Entered{}, err
	}
	return Entered{Folder: folder, Lines: []string{"Moved session to " + folder + ".", line}}, nil
}
