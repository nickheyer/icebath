package sqlite

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	sessions.Register(registries.Sessions, registries.Config)
	doctor.Register(registries.Doctor, registries.Sessions)
	backup.Register(registries.Backup)
}
