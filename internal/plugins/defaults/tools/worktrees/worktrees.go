package worktrees

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/slash"
)

func Register(registries *plugins.Registries) {
	verbs := server.Register(registries.Server, registries.Config, registries.Worktrees.Host(), registries.Sessions, registries.Projects.Host())
	registerTools(registries.Tools, registries.Worktrees.Host())
	slash.Register(registries.Slash, verbs)
	hooks.Register(registries.Hooks, registries.Worktrees.Host())
}
