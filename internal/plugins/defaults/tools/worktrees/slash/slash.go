package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/worktrees/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
}

// Register adds /worktree to registry.
func Register(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

// Commands returns /worktree, which lists, makes, prunes, restores and settles the git worktrees of the repository the caller's session
// works in through the verbs WorktreeService runs. It acts on the server's computer, so only a client on that computer gets it.
func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "worktree", Aliases: []string{"worktrees"}, Usage: server.Usage,
		Help: "List, make, prune, restore and settle git worktrees", LocalOnly: true, Sessionless: true, Run: c.worktree}}
}

// worktree answers /worktree, turning a usage mistake into the answer that explains it.
func (c commands) worktree(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, call))
}
