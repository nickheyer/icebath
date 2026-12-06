package googlemeet

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/tools"
)

// Google Meet: a bot that joins a call by its address, as a guest or as the Google account signed in to its own browser, waits to be let
// in, writes down what is said from the call's captions with who said it and when, says in the call's chat who it is, speaks there in the
// profile's voice when asked, and leaves. Here or on a peer. Calls are driven by a service of each icebath and outlive the window that
// asked for them. A summary goes where it was asked once the call ends. Five tools for the agent, /meet, the Google Meet screen, and the
// routes another icebath sends its bot through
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
	app.Register(registries.App)
	doctor.Register(registries.Doctor, calls)
	status.Register(registries.Status, calls)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, calls)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
	registerPause(registries.Pause, registries.Config, calls)
}
