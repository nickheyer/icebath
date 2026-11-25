package openclaw

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/openclaw/migrate"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/openclaw/sessions"
)

func Register(registries *plugins.Registries) {
	sessions.Register(registries.Sessions)
	migrate.Register(registries.Migrate)
}
