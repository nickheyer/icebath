package claudecode

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/claudecode/migrate"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/claudecode/sessions"
)

func Register(registries *plugins.Registries) {
	sessions.Register(registries.Sessions)
	migrate.Register(registries.Migrate)
}
