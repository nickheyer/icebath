package hooks

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/projects"
)

// Register wires project session-move callbacks to the hooks dispatcher.
func Register(host *projects.Projects, points *hooks.Hooks) {
	host.Moving(func(ctx context.Context, cfg *config.Config, moved projects.Moved) {
		points.Fire(ctx, cfg, hooks.SessionMoved{Session: moved.Session, From: moved.From, To: moved.To, Branch: moved.Branch, Root: moved.Root,
			Project: moved.Project, Title: moved.Name})
	})
}
