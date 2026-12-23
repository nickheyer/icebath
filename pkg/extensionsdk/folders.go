package extensionsdk

import (
	"context"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// SessionWhere describes a session's working directory, git state, and project metadata.
type SessionWhere struct {
	Folder                            string
	GitRoot, GitBranch                string
	Worktree                          bool
	Repository                        string
	ProjectID, Project, ProjectFolder string
	// Lines contains formatted output lines describing the directory change in MoveSession.
	Lines []string
}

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
