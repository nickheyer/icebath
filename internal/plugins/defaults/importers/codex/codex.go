package codex

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/codex/migrate"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/codex/sessions"
)

func Register(registries *plugins.Registries) {
	sessions.Register(registries.Sessions)
	migrate.Register(registries.Migrate)
}
