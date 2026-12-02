package codexappserver

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/programs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/uninstall"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/views"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	codex := transport.Register(registries.Transport, registries.Config, registries.Provider, registries.Sessions, registries.Tools,
		registries.Packages, registries.Terminal, registries.Server, registries.Models)
	server.Register(registries.Server, registries.Config, codex, registries.Provider)
	slash.Register(registries.Slash, codex, registries.Provider)
	views.Register(registries.Views)
	app.Register(registries.App)
	programs.Register(registries.Programs)
	doctor.Register(registries.Doctor, codex, registries.Provider, registries.Credentials)
	status.Register(registries.Status, codex)
	security.Register(registries.Security, codex)
	uninstall.Register(registries.Uninstall, codex)
	monitoring.Register(registries.Monitoring, codex)
	backup.Register(registries.Backup)
}
