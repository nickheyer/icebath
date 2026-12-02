package hooks

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/projects"
)

// Has the hook point on_session_move hear of every session that moved to work in another folder, and the extensions that hook it with it
func Register(host *projects.Projects, points *hooks.Hooks) {
	host.Moving(func(ctx context.Context, cfg *config.Config, moved projects.Moved) {
		points.Fire(ctx, cfg, hooks.SessionMoved{Session: moved.Session, From: moved.From, To: moved.To, Branch: moved.Branch, Root: moved.Root,
			Project: moved.Project, Title: moved.Title})
	})
}
