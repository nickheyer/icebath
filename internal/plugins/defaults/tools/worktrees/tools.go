package worktrees

import (
	"sync"

	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	worktreesconfig "github.com/nickheyer/icebath/v2/internal/worktrees/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Brings back the removed worktree a session works in as its tools are readied, so its commands and files have their folder again
type registrant struct {
	worktrees *worktrees.Worktrees
	// One recreation at a time, so two calls readied together make the tree once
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

// Worktrees keep apart the files sessions change, so their options sit with the group of the file tools
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Files", Sections: []string{worktreesconfig.Key}}}
}
