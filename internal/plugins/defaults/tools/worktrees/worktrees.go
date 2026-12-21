package worktrees

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/launch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/slash"
)

func Register(registries *plugins.Registries) {
	trees := new(launch.Trees)
	server.Register(registries.Server, registries.Config, registries.Worktrees.Host(), registries.Sessions, registries.Projects.Host())
	registerTools(registries.Tools, registries.Worktrees.Host())
	slash.Register(registries.Slash)
	cli.Register(registries.CLI)
	// Retain active worktrees for app screens registered later.
	registries.Made.Keep(trees)
	launch.Register(registries.Launch, trees)
}
