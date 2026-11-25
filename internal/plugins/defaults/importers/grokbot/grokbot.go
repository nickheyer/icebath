package grokbot

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/importers/grokbot/migrate"
)

func Register(registries *plugins.Registries) {
	migrate.Register(registries.Migrate)
}
