package rooms

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/seats"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// Registers Rooms, where several profiles answer one user together, each member in turn. The profiles can be on this computer or on its
// peers. It adds the discussion settings, the store every profile shares and the runtime. It adds the helper model task that picks who
// answers a message in a room that routes automatically. The runtime answers the replies members owe with runs on their profiles through
// the runner host, or at the icebath where a member lives. It also adds the chat and the routes for programs, the syncs for rooms shared
// with peers, /rooms, the HTTP API with the seats other icebaths give the profiles here, the upkeep for a profile's seats and shares when
// it is renamed or deleted, the peer counts, the checks, the report and the backup rules
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	host := registries.Runner.Host()
	reach := registries.Peers.Host()
	store := room.New(registries.Config, host)
	registries.Auxiliary.Register(turns.Router{})
	runtime := turns.New(registries.Config, store, host, registries.Terminal.Host(), registries.Approvals.Host(), registries.Hooks.Host(),
		reach, turns.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport,
			Credentials: registries.Credentials})
	// The process key of this icebath, which the runtime records as the home of the members it serves and of the tries it admits
	runtime.Keyed(registries.Sessions.Key)
	verbs := server.Register(registries.Server, registries.Config, store, runtime, host, reach)
	registerRunner(registries.Runner, runtime, store, verbs)
	registerHooks(registries.Hooks)
	seated := seats.New(registries.Config, store, host, registries.Terminal.Host(), registries.Approvals.Host())
	registerSlash(registries.Slash, verbs)
	api.Register(registries.API, verbs, seated)
	profile.Register(registries.Profile, registries.Config, store)
	registerPeers(registries.Peers, store)
	doctor.Register(registries.Doctor, store, host)
	status.Register(registries.Status, store)
	registerBackup(registries.Backup, store)
}
