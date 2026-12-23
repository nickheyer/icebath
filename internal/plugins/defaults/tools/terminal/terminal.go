package terminal

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/tools"
)

func Register(registries *plugins.Registries) {
	host := registries.Terminal.Host()
	config.Register(registries.Config)
	tools.Register(registries.Tools, registries.Config, host, registries.Approvals.Host(), registries.Skills, registries.Hooks.Host())
	registerHooks(registries.Hooks)
	prompt.Register(registries.Prompt, host, registries.Desktop.Host())
	slash.Register(registries.Slash, registries.Sessions, host, registries.Tools)
	server.Register(registries.Server, registries.Config, registries.Sessions, host, registries.Approvals.Host())
	registerBackup(registries.Backup)
}
