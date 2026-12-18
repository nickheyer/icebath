package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/references/preview"
	"github.com/nickheyer/icebath/v2/internal/server"
	referencesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1"
)

// codes maps a preview failure to the status a client branches on.
var codes = sync.OnceValue(func() map[preview.Kind]connect.Code {
	return map[preview.Kind]connect.Code{
		preview.Invalid:  connect.CodeInvalidArgument,
		preview.Missing:  connect.CodeNotFound,
		preview.Unlinked: connect.CodeFailedPrecondition,
		preview.Limited:  connect.CodeResourceExhausted,
		preview.Down:     connect.CodeUnavailable,
	}
})

// failed converts a preview error into a Connect error.
func failed(err error) error {
	if fail, ok := errors.AsType[*preview.Failure](err); ok {
		return connect.NewError(codes()[fail.Kind], fail.Detail)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, "The preview took too long. Try again.")
	}
	return connect.NewError(connect.CodeCanceled, "The preview was canceled before it finished.")
}

// PullRequest previews a GitHub pull request for a link card, read with the profile's GitHub credentials.
func (s *service) PullRequest(ctx context.Context, request *referencesv1.PullRequestRequest) (*referencesv1.PullRequestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	owner, repo, number := request.GetOwner(), request.GetRepo(), request.GetNumber()
	if owner == "" && repo == "" && number == 0 {
		var ok bool
		if owner, repo, number, ok = preview.PullLink(request.GetLink()); !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				"Give the owner, repository and number of the pull request, or paste its GitHub link.")
		}
	}
	pr, err := s.references.Previews().PullRequest(ctx, cfg, owner, repo, number)
	if err != nil {
		return nil, failed(err)
	}
	return &referencesv1.PullRequestResponse{Owner: pr.Owner, Repo: pr.Repo, Number: pr.Number, Title: pr.Title, State: pr.State,
		Draft: pr.Draft, Merged: pr.Merged, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef, Author: pr.Author, Excerpt: pr.Excerpt, Url: pr.URL,
		Private: pr.Private, Additions: pr.Additions, Deletions: pr.Deletions, ChangedFiles: pr.ChangedFiles, UpdatedAt: pr.UpdatedAt,
		Stale: pr.Stale}, nil
}

// Issue previews a Linear issue for a link card, read with the profile's LINEAR_API_KEY.
func (s *service) Issue(ctx context.Context, request *referencesv1.IssueRequest) (*referencesv1.IssueResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	workspace, identifier := request.GetWorkspace(), request.GetIdentifier()
	if workspace == "" && identifier == "" {
		var ok bool
		if workspace, identifier, ok = preview.IssueLink(request.GetLink()); !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				"Give the workspace and identifier of the issue, or paste its Linear link.")
		}
	}
	issue, err := s.references.Previews().Issue(ctx, cfg, workspace, identifier)
	if err != nil {
		return nil, failed(err)
	}
	out := &referencesv1.IssueResponse{Workspace: issue.Workspace, Identifier: issue.Identifier, Title: issue.Title,
		StateName: issue.StateName, StateType: issue.StateType, StateColor: issue.StateColor, Priority: int32(issue.Priority),
		PriorityLabel: issue.PriorityLabel, Assignee: issue.Assignee, TeamKey: issue.TeamKey, TeamName: issue.TeamName,
		ProjectName: issue.ProjectName, Excerpt: issue.Excerpt, Url: issue.URL, UpdatedAt: issue.UpdatedAt, Stale: issue.Stale}
	for _, label := range issue.Labels {
		out.Labels = append(out.Labels, &referencesv1.IssueLabel{Name: label.Name, Color: label.Color})
	}
	return out, nil
}
