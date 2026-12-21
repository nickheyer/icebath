package lsp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	manager := tools.Register(registries.Config, registries.Tools, registries.Profile, registries.Sessions, registries.Worktrees, registries.Terminal.Host(),
		registries.Packages.Host())
	server.Register(registries.Server, registries.Config, manager)
	slash.Register(registries.Slash, status.Register(registries.Status, manager))
	registerDoctor(registries.Doctor, manager)
	cli.Register(registries.CLI)
	registerBackup(registries.Backup)
}
