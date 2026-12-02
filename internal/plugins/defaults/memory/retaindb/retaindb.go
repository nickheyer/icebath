package retaindb

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb/memory"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	memory.Register(registries.Memory, registries.Tools)
	app.Register(registries.Views)
}
