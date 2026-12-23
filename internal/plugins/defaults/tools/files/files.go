package files

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	tools.Register(registries.Tools, registries.Profile, registries.Terminal.Host(), registries.Web, registries.Skills, registries.Packages.Host(),
		registries.Models, registries.Memory)
	registerAcp(registries.ACP)
}
