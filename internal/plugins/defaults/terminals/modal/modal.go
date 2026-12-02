package modal

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/modal/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/modal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/modal/terminal"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/modal/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	backup.Register(registries.Backup)
	uninstall.Register(registries.Uninstall)
}
