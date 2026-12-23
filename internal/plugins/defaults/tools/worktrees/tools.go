package worktrees

import (
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// registrant recreates missing session worktrees during tool initialization.
type registrant struct {
	worktrees *worktrees.Worktrees
	// Serializes worktree recreation when concurrent tool preparations race.
	mu sync.Mutex
}

func registerTools(registry *tools.Registry, host *worktrees.Worktrees) {
	registry.Register(&registrant{worktrees: host})
}

func (r *registrant) Tools() []tools.Def { return nil }

func (r *registrant) Prepare(env *tools.Env) {
	if env.Cwd == "" {
		return
	}
	if fsx.Exists(env.Cwd) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.worktrees.Recreate(env.Config, env.Cwd, "")
}

// Groups attaches worktree settings to the Files tool group.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Files", Sections: []string{worktreesconfig.Key}}}
}
