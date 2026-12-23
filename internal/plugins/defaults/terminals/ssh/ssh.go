package ssh

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh/terminal"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	registerUninstall(registries.Uninstall)
	security.Register(registries.Security)
}
