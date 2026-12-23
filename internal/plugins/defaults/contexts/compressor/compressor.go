package compressor

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/contexts/compressor/engine"
)

func Register(registries *plugins.Registries) {
	engine.Register(registries.Contexts)
	registerAuxiliary(registries.Auxiliary)
}
