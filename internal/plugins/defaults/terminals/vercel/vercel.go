package vercel

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/vercel/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/vercel/terminal"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
}
