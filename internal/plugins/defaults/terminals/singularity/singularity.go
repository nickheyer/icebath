package singularity

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity/terminal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	uninstall.Register(registries.Uninstall)
}
