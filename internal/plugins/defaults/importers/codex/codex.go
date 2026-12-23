package codex

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/codex/migrate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/codex/sessions"
)

func Register(registries *plugins.Registries) {
	sessions.Register(registries.Sessions)
	migrate.Register(registries.Migrate)
}
