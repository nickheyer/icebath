package openbot

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/openbot/migrate"
)

func Register(registries *plugins.Registries) {
	migrate.Register(registries.Migrate)
}
