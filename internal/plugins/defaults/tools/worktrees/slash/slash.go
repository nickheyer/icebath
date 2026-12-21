package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Register adds /worktree to registry.
func Register(registry *slash.Registry) {
	command := views.Of("worktree", "[new [name]|list|prune [--dry-run]]", "Create, list and clean up git worktrees", worktrees)
	command.Aliases = []string{"worktrees"}
	registry.Register(slash.Commands{command})
}

// worktrees lists the git worktrees of the repository the caller's folder is in. Creating and pruning one go through
// WorktreesService, which the worktree view calls.
func worktrees(ctx context.Context, cfg *config.Config, call *slash.Call, _ string) (string, error) {
	repo, lines, err := server.Listed(ctx, cfg, call.Cwd)
	if err != nil {
		return "", errors.New(rpcerr.Reason(ctx, err))
	}
	if repo == "" {
		return "This folder is in no git repository, so it has no worktrees.", nil
	}
	if len(lines) == 0 {
		return "The worktrees of " + repo + " could not be listed.", nil
	}
	return strs.Capital(strs.Count(len(lines), "worktree")) + " of " + repo + ":\n- " + strings.Join(lines, "\n- "), nil
}
