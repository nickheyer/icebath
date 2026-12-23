package cursor

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	cursorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/cursor/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/cursor/migrate"
)

func Register(registries *plugins.Registries) {
	cursorconfig.Register(registries.Config)
	migrate.Register(registries.Migrate)
}
