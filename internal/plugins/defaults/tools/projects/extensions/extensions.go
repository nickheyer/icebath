package extensions

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type answers struct {
	projects *projects.Projects
	sessions *sessions.Registry
}

// Where the sessions of a profile work, which extensions read and move: the folder of a session with its repository, worktree and
// project, and the move of a session to another folder under the rules of a person's /cd from a chat app
func Register(registry *extensions.Registry, host *projects.Projects, stores *sessions.Registry) {
	a := answers{projects: host, sessions: stores}
	registry.Register(extensions.Parts{Serve: []extensions.Answer{
		{Request: &protocolv1.SessionFolder{}, Name: "session_folder", Grant: "folders", Noun: "the folders your sessions work in",
			Trust: "Reads the folder each of your sessions works in, with its project and git branch, and hears when a session moves.",
			Limit: 30 * time.Second, Often: 600, Serve: a.folder},
		{Request: &protocolv1.SessionCd{}, Name: "session_cd", Grant: "cd", Noun: "moves of your sessions to other folders",
			Trust: "Moves your sessions to work in other folders inside the one each works in or of a project, as /cd does from a chat app.",
			Limit: 30 * time.Second, Often: 30, Together: 2, Serve: a.cd},
	}})
}

// Where a session of the extension's profile works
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

// Moves a session of the extension's profile to another folder, as /cd does from a chat app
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

// The folder with the git repository and branch it lies in, whether it is a worktree of another checkout, and its project
func (a answers) where(ctx context.Context, folder string) *protocolv1.SessionWhere {
	out := &protocolv1.SessionWhere{Folder: folder}
	if folder == "" {
		return out
	}
	out.GitRoot = git.Root(ctx, folder, nil)
	if out.GitRoot != "" {
		branch, _ := git.Output(ctx, folder, nil, 5*time.Second, "branch", "--show-current")
		out.GitBranch = strings.TrimSpace(branch)
		// A worktree keeps its own git folder inside the common one of the repository's main checkout
		dirs, ok := git.Output(ctx, folder, nil, 5*time.Second, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
		if lines := strings.Fields(dirs); ok && len(lines) == 2 && filepath.Clean(lines[0]) != filepath.Clean(lines[1]) {
			out.Worktree, out.Repository = true, filepath.Dir(filepath.Clean(lines[1]))
		}
	}
	if project, ok := a.projects.Of(fsx.Resolved(folder)); ok {
		out.ProjectId, out.Project, out.ProjectFolder = project.ID, project.Title(), project.Main()
	}
	return out
}
