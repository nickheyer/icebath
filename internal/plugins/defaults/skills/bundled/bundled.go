package bundled

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/bundled/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/bundled/packages"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerSkills(registries.Skills)
	packages.Register(registries.Packages)
}
