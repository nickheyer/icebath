package clarify

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/clarify/tools"
)

func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools)
}
