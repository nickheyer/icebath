package ironproxy

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/programs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	egress := terminal.Register(registries.Terminal, registries.Profile, registries.Config, registries.Packages, registries.Secrets)
	server.Register(registries.Server, registries.Config, egress, registries.Secrets)
	slash.Register(registries.Slash, registries.Config, egress, registries.Sessions)
	status.Register(registries.Status, egress)
	doctor.Register(registries.Doctor, egress)
	security.Register(registries.Security)
	cli.Register(registries.CLI)
	app.Register(registries.App)
	programs.Register(registries.Programs)
	backup.Register(registries.Backup)
}
