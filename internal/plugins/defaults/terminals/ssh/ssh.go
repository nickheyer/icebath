package ssh

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/terminal"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	uninstall.Register(registries.Uninstall)
	security.Register(registries.Security)
}
