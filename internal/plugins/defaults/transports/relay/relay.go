package relay

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/status"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	relay := server.New(registries.Config, registries.Provider, registries.Credentials, registries.Transport, registries.Models,
		registries.Runner.Host())
	registries.Runner.Register(relay)
	server.Serve(registries.Server, registries.Config, relay)
	slash.Register(registries.Slash, relay, registries.Provider)
	doctor.Register(registries.Doctor, relay)
	status.Register(registries.Status, relay)
	security.Register(registries.Security, relay)
	monitoring.Register(registries.Monitoring, relay)
	registerBackup(registries.Backup)
}
