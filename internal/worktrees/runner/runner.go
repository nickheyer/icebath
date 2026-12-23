package runner

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
)

// look is how often profiles are checked for due worktree upkeep; each profile is pruned at most once per worktrees.UpkeepEvery.
const look = 10 * time.Minute

type pruning struct {
	config *config.Config
	trees  *worktrees.Worktrees
}

// Register adds the periodic worktree pruning service to the runner host.
func Register(host *runner.Runner, cfg *config.Config, trees *worktrees.Worktrees) {
	host.Register(pruning{config: cfg, trees: trees})
}

// Sources returns nil because pruning does not start agent runs.
func (pruning) Sources() []runner.Source {
	return nil
}

func (pruning) Service() runner.Service {
	return runner.Service{Name: "worktrees", Title: "Worktree cleanup",
		About: "Prunes idle worktrees in repositories where icebath made worktrees", Claims: true}
}

// Start prunes due profiles at once and then every look, one profile and repository at a time so git never runs side by side.
func (p pruning) Start(ctx context.Context, host *runner.Runner) error {
	sweep := func(ctx context.Context) error {
		// Paused profiles are skipped; their upkeep runs once they resume.
		for _, name := range host.Starting() {
			if ctx.Err() != nil {
				return nil
			}
			p.trees.Upkeep(ctx, p.config.In(name))
		}
		return nil
	}
	sweep(ctx)
	return runner.Every(ctx, func() time.Duration { return look }, sweep)
}
