package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// startTree makes the git worktree a new session of profile starts in, when its create request asks for one, or leaves it to the
// profile's tools.worktrees.own_tree setting and that is on. It returns nil when the session starts in the folder the request names. A
// child session works in its parent's folder and never gets one.
func (s *service) startTree(ctx context.Context, profile string, request *sessionsv1.CreateRequest) (*worktrees.Owned, error) {
	if s.worktrees == nil || request.GetParentId() != "" {
		return nil, nil
	}
	cfg, err := s.profileConfig(ctx, profile)
	if err != nil {
		return nil, err
	}
	return s.worktrees.Begin(ctx, cfg, request.GetDirectory(), request.Worktree, request.GetWorktreeName())
}

// ownTree gives tree, which startTree made, to session, created in it: the server settles it when the session ends.
func (s *service) ownTree(profile string, tree *worktrees.Owned, session *sessionsv1.Session) {
	if tree != nil {
		s.worktrees.Own(s.config.In(profile), *tree, session)
	}
}

// abandonTree removes tree, which startTree made for a session that was not created in it.
func (s *service) abandonTree(tree *worktrees.Owned) {
	if tree != nil {
		s.worktrees.Abandon(*tree)
	}
}

// markTrees fills the worktree of each listed session that works in a worktree of its own.
func (s *service) markTrees(listed ...*sessionsv1.Session) {
	if s.worktrees != nil {
		s.worktrees.Mark(listed...)
	}
}
