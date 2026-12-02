package byterover

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/memory"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/packages"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	memory.Register(registries.Memory, registries.Packages, registries.Terminal, registries.Runner)
	app.Register(registries.Views)
	backup.Register(registries.Backup)
}
