package extensions

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type answers struct {
	projects *projects.Projects
	sessions *sessions.Registry
}

// Registers extension RPCs to inspect and change a session's working folder
func Register(registry *extensions.Registry, host *projects.Projects, stores *sessions.Registry) {
	a := answers{projects: host, sessions: stores}
	registry.Register(extensions.Parts{Serve: []extensions.Answer{
		{Request: &protocolv1.SessionFolder{}, Name: "session_folder", Grant: "folders", Noun: "the folders your sessions work in",
			Trust: "Reads each session's working folder, project, and git branch, and receives folder-change events.",
			Limit: 30 * time.Second, Often: 600, Serve: a.folder},
		{Request: &protocolv1.SessionCd{}, Name: "session_cd", Grant: "cd", Noun: "session moves to other folders",
			Trust: "Moves your sessions to other folders inside their current folder or inside a project, like /cd from a chat app.",
			Limit: 30 * time.Second, Often: 30, Together: 2, Serve: a.cd},
	}})
}

// Returns the working folder and repository info for a session in the caller's profile
func (a answers) folder(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SessionFolder)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	store, err := a.sessions.Of(asker.Config)
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, asked.GetSession())
	if err != nil {
		return nil, err
	}
	return a.where(ctx, session.GetDirectory()), nil
}

// Moves a session in the caller's profile to another folder using /cd rules
func (a answers) cd(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SessionCd)
	if err := asker.Owned(ctx, asked.GetSession()); err != nil {
		return nil, err
	}
	moved, err := a.projects.Move(ctx, asker.Config, asked.GetSession(), asked.GetFolder(), true)
	if err != nil {
		return nil, err
	}
	out := a.where(ctx, moved.Folder)
	for _, line := range moved.Lines {
		if line != "" {
			out.Lines = append(out.Lines, line)
		}
	}
	return out, nil
}

// Collects git repository, worktree, and project details for folder
func (a answers) where(ctx context.Context, folder string) *protocolv1.SessionWhere {
	out := &protocolv1.SessionWhere{Folder: folder}
	if folder == "" {
		return out
	}
	out.GitRoot = git.Root(ctx, folder, nil)
	if out.GitRoot != "" {
		branch, _ := git.Output(ctx, folder, nil, 5*time.Second, "branch", "--show-current")
		out.GitBranch = strings.TrimSpace(branch)
		// Linked worktrees have a distinct git-dir inside the repository's common git directory
		dirs, ok := git.Output(ctx, folder, nil, 5*time.Second, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
		if lines := strings.Fields(dirs); ok && len(lines) == 2 && filepath.Clean(lines[0]) != filepath.Clean(lines[1]) {
			out.Worktree, out.Repository = true, filepath.Dir(filepath.Clean(lines[1]))
		}
	}
	if project, ok := a.projects.Of(fsx.Resolved(folder)); ok {
		out.ProjectId, out.Project, out.ProjectFolder = project.ID, project.Name, project.Main()
	}
	return out
}
