package local

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills, registries.Packages.Host())
}
