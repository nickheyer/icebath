package lsp

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	manager := tools.Register(registries.Config, registries.Tools, registries.Profile, registries.Sessions, registries.Worktrees, registries.Terminal.Host(),
		registries.Packages.Host())
	server.Register(registries.Server, registries.Config, manager)
	status.Register(registries.Status, manager)
	slash.Register(registries.Slash, manager)
	registerDoctor(registries.Doctor, manager)
	registerBackup(registries.Backup)
}
