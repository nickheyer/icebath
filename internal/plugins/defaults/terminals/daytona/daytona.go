package daytona

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/daytona/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/daytona/terminal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/daytona/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	uninstall.Register(registries.Uninstall)
}
