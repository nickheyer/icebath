package worktrees

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/launch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/server"
)

func Register(registries *plugins.Registries) {
	trees := new(launch.Trees)
	server.Register(registries.Server, registries.Config, registries.Worktrees.Host(), registries.Sessions, registries.Projects.Host())
	registerTools(registries.Tools, registries.Worktrees.Host())
	cli.Register(registries.CLI)
	// Keeps this terminal's trees for the screens a terminal app registers later
	registries.Made.Keep(trees)
	launch.Register(registries.Launch, trees)
}
