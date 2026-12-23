package retaindb

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/retaindb/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/retaindb/memory"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	memory.Register(registries.Memory, registries.Tools)
}
