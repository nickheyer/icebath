package codexappserver

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/tools"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	codex := transport.Register(registries.Transport, registries.Config, registries.Provider, registries.Sessions, registries.Tools,
		registries.Packages, registries.Terminal, registries.Server, registries.Models)
	tools.Register(registries.Tools)
	server.Register(registries.Server, registries.Config, codex, registries.Provider)
	slash.Register(registries.Slash, codex, registries.Provider)
	doctor.Register(registries.Doctor, codex, registries.Provider, registries.Credentials)
	status.Register(registries.Status, codex)
	security.Register(registries.Security, codex)
	uninstall.Register(registries.Uninstall, codex)
	monitoring.Register(registries.Monitoring, codex)
	registerBackup(registries.Backup)
}
