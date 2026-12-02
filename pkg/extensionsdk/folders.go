package extensionsdk

import (
	"context"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Where a session works
type SessionWhere struct {
	Folder string
	// Root of the git repository the folder lies in and its branch, empty outside one
	GitRoot, GitBranch string
	// The folder is a worktree of the repository whose main checkout is named, rather than that checkout
	Worktree   bool
	Repository string
	// Project the folder lies in, by its id and name, and the project's main folder; empty for none
	ProjectID, Project, ProjectFolder string
	// What the person is told of a move, line by line, for MoveSession
	Lines []string
}

// Where a session works, as the protocol tells it
func sessionWhere(w *protocolv1.SessionWhere) SessionWhere {
	return SessionWhere{Folder: w.GetFolder(), GitRoot: w.GetGitRoot(), GitBranch: w.GetGitBranch(), Worktree: w.GetWorktree(),
		Repository: w.GetRepository(), ProjectID: w.GetProjectId(), Project: w.GetProject(), ProjectFolder: w.GetProjectFolder(),
		Lines: w.GetLines()}
}

func (h *host) SessionFolder(ctx context.Context, sessionID string) (SessionWhere, error) {
	var out protocolv1.SessionWhere
	if err := h.request(ctx, &protocolv1.SessionFolder{Session: sessionID}, &out); err != nil {
		return SessionWhere{}, err
	}
	return sessionWhere(&out), nil
}

func (h *host) MoveSession(ctx context.Context, sessionID, folder string) (SessionWhere, error) {
	var out protocolv1.SessionWhere
	if err := h.request(ctx, &protocolv1.SessionCd{Session: sessionID, Folder: folder}, &out); err != nil {
		return SessionWhere{}, err
	}
	return sessionWhere(&out), nil
}
