package modal

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/modal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/modal/terminal"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
}
