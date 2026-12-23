package googlemeet

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/api"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/tools"
)

// Register registers the Google Meet plugin: agent tools, /meet command, HTTP API, runner, peer routes, and lifecycle hooks.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	calls := meet.New(registries.Config, registries.Browser.Host(), registries.Speech.Host(), registries.Runner.Host(),
		registries.Peers.Host(), meet.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport,
			Credentials: registries.Credentials})
	calls.Hears(registries.Gateway)
	registerAuxiliary(registries.Auxiliary)
	registerRunner(registries.Runner, calls)
	tools.Register(registries.Tools, calls)
	api.Register(registries.API, calls)
	registerPeers(registries.Peers, calls)
	server.Register(registries.Server, registries.Config, calls)
	registerSlash(registries.Slash, registries.Config, calls)
	doctor.Register(registries.Doctor, calls)
	status.Register(registries.Status, calls)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, calls)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
	registerPause(registries.Pause, registries.Config, calls)
}
