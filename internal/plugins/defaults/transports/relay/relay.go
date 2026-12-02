package relay

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/status"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	relay := server.New(registries.Config, registries.Provider, registries.Credentials, registries.Transport, registries.Models,
		registries.Runner.Host())
	registries.Runner.Register(relay)
	server.Serve(registries.Server, registries.Config, relay)
	slash.Register(registries.Slash, relay)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, relay)
	status.Register(registries.Status, relay)
	security.Register(registries.Security, relay)
	monitoring.Register(registries.Monitoring, relay)
	backup.Register(registries.Backup)
}
