package bundled

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/bundled/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/bundled/packages"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerSkills(registries.Skills)
	packages.Register(registries.Packages)
}
