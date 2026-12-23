package vision

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/vision/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/vision/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerAuxiliary(registries.Auxiliary)
	tools.Register(registries.Tools, registries.Terminal.Host())
}
