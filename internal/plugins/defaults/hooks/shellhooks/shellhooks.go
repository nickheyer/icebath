package shellhooks

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/launch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/status"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	shell := hooks.Register(registries.Hooks, registries.Packages.Host(), registries.Terminal.Host())
	shell.Hears(registries.Gateway)
	registerProfile(registries.Profile, registries.Config, shell)
	server.Register(registries.Server, registries.Config, shell, registries.Hooks.Host(), registries.Tools)
	slash.Register(registries.Slash, shell)
	doctor.Register(registries.Doctor, shell)
	security.Register(registries.Security, shell)
	status.Register(registries.Status, shell)
	migrate.Register(registries.Migrate, shell)
	cli.Register(registries.CLI)
	launch.Register(registries.Launch)
	registerBackup(registries.Backup)
}
