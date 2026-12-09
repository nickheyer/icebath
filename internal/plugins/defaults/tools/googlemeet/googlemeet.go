package googlemeet

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/tools"
)

// Registers Google Meet: a bot joins a call by its address, as a guest or with the Google account signed in to its own browser. It waits for
// admission, writes down the call's captions with the speaker and the time, introduces itself in the call's chat, speaks there in the
// profile's voice when asked, and leaves. It works here or on a peer. A service in each icebath drives the calls, so they outlive the window
// that started them. A summary goes to the requested place when the call ends. It adds five tools for the agent, /meet, and the routes
// another icebath sends its bot through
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
