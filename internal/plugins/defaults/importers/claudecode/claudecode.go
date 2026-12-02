package claudecode

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/claudecode/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/claudecode/sessions"
)

func Register(registries *plugins.Registries) {
	sessions.Register(registries.Sessions)
	migrate.Register(registries.Migrate)
}
