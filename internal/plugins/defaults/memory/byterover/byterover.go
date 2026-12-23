package byterover

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/byterover/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/byterover/memory"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/byterover/packages"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	memory.Register(registries.Memory, registries.Packages, registries.Terminal, registries.Runner)
	registerBackup(registries.Backup)
}
