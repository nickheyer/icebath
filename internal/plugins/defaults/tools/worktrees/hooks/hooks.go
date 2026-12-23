package hooks

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
)

type points struct {
	worktrees *worktrees.Worktrees
}

// Register adds the worktree callbacks of session deletion to registry.
func Register(registry *hooks.Registry, host *worktrees.Worktrees) {
	registry.Register(points{worktrees: host})
}

// Hooks settles, by the server's own rule, the worktrees deleted or archived sessions owned, and tells what became of them.
func (p points) Hooks(cfg *config.Config) []hooks.Hook {
	return []hooks.Hook{
		{Point: hooks.SessionDelete, Name: "worktrees[deleted]", Owner: "worktrees", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result,
			error) {
			deleted, ok := event.(hooks.Deleted)
			if !ok {
				return nil, nil
			}
			lines := p.worktrees.Deleted(ctx, cfg, append([]string{deleted.Session}, deleted.IDs...), deleted.Reason)
			if len(lines) == 0 {
				return nil, nil
			}
			return &hooks.Result{Message: strings.Join(lines, "\n")}, nil
		}},
	}
}
