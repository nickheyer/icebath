package contexts

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/contexts/compressor"
)

func Register(registries *plugins.Registries) {
	compressor.Register(registries)
}
