package optional

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/optional/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/optional/skills"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	skills.Register(registries.Skills)
}
