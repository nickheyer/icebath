package cursor

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	cursorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/cursor/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/cursor/migrate"
)

func Register(registries *plugins.Registries) {
	cursorconfig.Register(registries.Config)
	migrate.Register(registries.Migrate)
}
