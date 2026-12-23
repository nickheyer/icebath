package worktrees

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/worktrees/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/worktrees/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/worktrees/slash"
)

func Register(registries *plugins.Registries) {
	verbs := server.Register(registries.Server, registries.Config, registries.Worktrees.Host(), registries.Sessions, registries.Projects.Host())
	registerTools(registries.Tools, registries.Worktrees.Host())
	slash.Register(registries.Slash, verbs)
	hooks.Register(registries.Hooks, registries.Worktrees.Host())
}
