package vercel

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/vercel/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/vercel/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/vercel/terminal"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/vercel/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	backup.Register(registries.Backup)
	uninstall.Register(registries.Uninstall)
}
