package openclaw

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	openclawconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/openclaw/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/openclaw/migrate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/openclaw/sessions"
)

func Register(registries *plugins.Registries) {
	openclawconfig.Register(registries.Config)
	sessions.Register(registries.Sessions)
	migrate.Register(registries.Migrate)
}
